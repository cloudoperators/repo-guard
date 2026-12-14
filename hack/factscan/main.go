// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// factscan is a read-only CLI that runs the repository-selector engine
// (internal/facts + internal/reposelect + the api/v1 selector types) against a
// live GitHub (Enterprise Server) organization and prints which repositories a
// selector would target. It never writes, so it is safe to point at a
// production org. See README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v93/github"
	"sigs.k8s.io/yaml"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
	"github.com/cloudoperators/repo-guard/internal/reposelect"
)

const defaultAPIURL = "https://api.github.com"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "factscan: "+err.Error())
		os.Exit(1)
	}
}

type options struct {
	apiURL      string
	token       string
	appID       int64
	appKeyFile  string
	installID   int64
	rulesetYAML string
	configFile  string
	org         string
	predicate   string
	asJSON      bool
	timeout     time.Duration
}

func parseFlags(args []string) (*options, error) {
	fs := flag.NewFlagSet("factscan", flag.ContinueOnError)
	o := &options{}
	fs.StringVar(&o.apiURL, "api-url", envOr("GITHUB_API_URL", defaultAPIURL),
		"GitHub API base URL (cloud https://api.github.com, GHES https://<host>/api/v3)")
	fs.StringVar(&o.token, "token", os.Getenv("GITHUB_TOKEN"), "installation token or PAT (alternative to -app-*)")
	fs.Int64Var(&o.appID, "app-id", envInt64("GH_APP_ID"), "GitHub App ID (with -app-key, -install-id)")
	fs.StringVar(&o.appKeyFile, "app-key", os.Getenv("GH_APP_PRIVATE_KEY_FILE"), "path to the GitHub App private key PEM")
	fs.Int64Var(&o.installID, "install-id", envInt64("GH_APP_INSTALLATION_ID"), "GitHub App installation ID for the org")
	fs.StringVar(&o.rulesetYAML, "ruleset", "", "GithubOrganizationRuleset YAML to read the org and selector from")
	fs.StringVar(&o.configFile, "config", "", "facts config YAML (non-code languages, custom probes); built-in defaults when empty")
	fs.StringVar(&o.org, "org", "", "organization (inline mode; ignored with -ruleset)")
	fs.StringVar(&o.predicate, "predicate", "", "single predicate for a quick check, e.g. is_code or custom:<name> (inline mode)")
	fs.BoolVar(&o.asJSON, "json", false, "emit a JSON report instead of a table")
	fs.DurationVar(&o.timeout, "timeout", 30*time.Minute, "overall deadline for the scan")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return o, nil
}

func run(args []string, out io.Writer) error {
	o, err := parseFlags(args)
	if err != nil {
		return err
	}
	org, sel, err := resolveSelector(o)
	if err != nil {
		return err
	}
	cfg := facts.DefaultConfig()
	if o.configFile != "" {
		if cfg, err = facts.LoadConfig(o.configFile); err != nil {
			return err
		}
	}
	if err := reposelect.Validate(sel.Match, cfg); err != nil {
		return fmt.Errorf("invalid selector: %w", err)
	}
	client, err := buildClient(o)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	rep, err := scan(ctx, client, org, sel, cfg)
	if err != nil {
		return err
	}
	if o.asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	return emitTable(out, rep)
}

// resolveSelector returns the org and selector from -ruleset, or builds a
// one-predicate selector from -org/-predicate.
func resolveSelector(o *options) (string, *v1.RepositorySelector, error) {
	if o.rulesetYAML != "" {
		raw, err := os.ReadFile(o.rulesetYAML)
		if err != nil {
			return "", nil, fmt.Errorf("read ruleset: %w", err)
		}
		var cr v1.GithubOrganizationRuleset
		if err := yaml.Unmarshal(raw, &cr); err != nil {
			return "", nil, fmt.Errorf("parse ruleset: %w", err)
		}
		if cr.Spec.RepositorySelector == nil {
			return "", nil, errors.New("ruleset has no spec.repositorySelector")
		}
		if cr.Spec.Organization == "" {
			return "", nil, errors.New("ruleset has no spec.organization")
		}
		return cr.Spec.Organization, cr.Spec.RepositorySelector, nil
	}
	if o.org == "" || o.predicate == "" {
		return "", nil, errors.New("set -ruleset, or both -org and -predicate")
	}
	return o.org, &v1.RepositorySelector{Match: v1.RepoCondition{Predicate: new(v1.RepoPredicate(o.predicate))}}, nil
}

// buildClient returns a go-github client authenticated with a token or a GitHub
// App installation.
func buildClient(o *options) (*github.Client, error) {
	base := strings.TrimRight(o.apiURL, "/")
	var opts []github.ClientOptionsFunc
	switch {
	case o.appID != 0 && o.appKeyFile != "" && o.installID != 0:
		tr, err := ghinstallation.NewKeyFromFile(http.DefaultTransport, o.appID, o.installID, o.appKeyFile)
		if err != nil {
			return nil, fmt.Errorf("app transport: %w", err)
		}
		tr.BaseURL = base // needed to mint installation tokens on GHES
		opts = append(opts, github.WithTransport(tr))
	case o.token != "":
		opts = append(opts, github.WithAuthToken(o.token))
	default:
		return nil, errors.New("no credentials: set -token/GITHUB_TOKEN or -app-id + -app-key + -install-id")
	}
	if base != defaultAPIURL {
		opts = append(opts, github.WithEnterpriseURLs(base+"/", base+"/"))
	}
	return github.NewClient(opts...)
}

// repoResult is one repository's classification.
type repoResult struct {
	Name         string `json:"name"`
	Included     bool   `json:"included"`
	Undetermined bool   `json:"undetermined,omitempty"`
	Excluded     bool   `json:"excluded,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

type report struct {
	Org          string       `json:"org"`
	Total        int          `json:"total"`
	Matched      int          `json:"matched"`
	Undetermined int          `json:"undetermined"`
	Excluded     int          `json:"excluded"`
	Include      []string     `json:"include"`
	Repos        []repoResult `json:"repos"`
}

// scan classifies every repository of the org: an excluded repo is never
// included, an unclassifiable repo is fail-safe included (kept in the stricter
// set), otherwise reposelect.Matches decides. Context cancellation is fatal.
func scan(ctx context.Context, client *github.Client, org string, sel *v1.RepositorySelector, cfg facts.Config) (*report, error) {
	g := facts.NewGatherer(client, org, cfg)
	repos, err := g.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	need := reposelect.Needs(sel.Match)

	rep := &report{Org: org, Total: len(repos), Include: []string{}}
	for _, r := range repos {
		res := repoResult{Name: r.GetName()}
		if slices.Contains(sel.Exclude, res.Name) {
			res.Excluded = true
			rep.Excluded++
			rep.Repos = append(rep.Repos, res)
			continue
		}
		switch f, ferr := g.GatherFacts(ctx, r, need); {
		case ferr != nil:
			if ctx.Err() != nil {
				return nil, fmt.Errorf("scan aborted: %w", ctx.Err())
			}
			res.Undetermined, res.Included, res.Reason = true, true, ferr.Error()
			rep.Undetermined++
		case reposelect.Matches(sel.Match, f):
			res.Included = true
			rep.Matched++
		}
		if res.Included {
			rep.Include = append(rep.Include, res.Name)
		}
		rep.Repos = append(rep.Repos, res)
	}
	slices.Sort(rep.Include)
	slices.SortFunc(rep.Repos, func(a, b repoResult) int { return strings.Compare(a.Name, b.Name) })
	return rep, nil
}

func emitTable(out io.Writer, rep *report) error {
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REPOSITORY\tINCLUDED\tNOTE")
	for _, r := range rep.Repos {
		note := ""
		switch {
		case r.Excluded:
			note = "excluded"
		case r.Undetermined:
			note = "UNDETERMINED (fail-safe included): " + r.Reason
		}
		_, _ = fmt.Fprintf(tw, "%s\t%v\t%s\n", r.Name, r.Included, note)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(out, "\norg=%s total=%d matched=%d undetermined=%d excluded=%d included=%d\n",
		rep.Org, rep.Total, rep.Matched, rep.Undetermined, rep.Excluded, len(rep.Include))
	return err
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt64(key string) int64 {
	n, _ := strconv.ParseInt(os.Getenv(key), 10, 64)
	return n
}
