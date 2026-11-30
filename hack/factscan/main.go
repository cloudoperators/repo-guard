// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// factscan is a standalone, read-only smoke / functional test harness for the
// fact-based repository selection engine that powers
// GithubOrganizationRuleset.spec.repositorySelector.
//
// It drives the SAME engine the operator runs in production — internal/facts
// (fact gathering), internal/reposelect (predicate-tree evaluation) and the
// api/v1 selector types — against a live GitHub (Enterprise Server) organization
// or the e2e mock server, and prints which repositories the selector would
// target. It never writes: the only output is a report, so it is safe to point
// at a production org to answer "what would this selector include right now?".
//
// This exists because the operator's selection logic otherwise only runs inside
// a reconcile loop (envtest or a real cluster). factscan lets you exercise it in
// detail — against a real org, with a real App key — without applying a CRD or
// standing up a controller.
//
// Auth (pick one):
//
//	-token / GITHUB_TOKEN            a static installation token or PAT
//	-app-id + -app-key + -install-id a GitHub App installation (ghinstallation)
//
// Selector input (pick one):
//
//	-ruleset <file>   a GithubOrganizationRuleset YAML (org + selector read from
//	                  it; the single-source-of-truth path)
//	-org + -predicate a quick inline check against one predicate
//
// Example:
//
//	factscan -api-url https://github.example.com/api/v3 \
//	  -app-id 123 -app-key ./app.pem -install-id 456 \
//	  -ruleset ./myruleset.yaml
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"sigs.k8s.io/yaml"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
	"github.com/cloudoperators/repo-guard/internal/ghrest"
	"github.com/cloudoperators/repo-guard/internal/reposelect"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "factscan: "+err.Error())
		os.Exit(1)
	}
}

type options struct {
	apiURL     string
	token      string
	appID      int64
	appKeyFile string
	installID  int64
	rulesetYAML string
	org        string
	predicate  string
	asJSON     bool
	timeout    time.Duration
}

func parseFlags(args []string) (*options, error) {
	fs := flag.NewFlagSet("factscan", flag.ContinueOnError)
	o := &options{}
	fs.StringVar(&o.apiURL, "api-url", envOr("GITHUB_API_URL", "https://api.github.com"),
		"GitHub API base URL (cloud https://api.github.com, GHES https://<host>/api/v3)")
	fs.StringVar(&o.token, "token", os.Getenv("GITHUB_TOKEN"),
		"static installation token or PAT (alternative to -app-*)")
	fs.Int64Var(&o.appID, "app-id", envInt64("GH_APP_ID"), "GitHub App ID (with -app-key, -install-id)")
	fs.StringVar(&o.appKeyFile, "app-key", os.Getenv("GH_APP_PRIVATE_KEY_FILE"), "path to the GitHub App private key PEM")
	fs.Int64Var(&o.installID, "install-id", envInt64("GH_APP_INSTALLATION_ID"), "GitHub App installation ID for the org")
	fs.StringVar(&o.rulesetYAML, "ruleset", "", "path to a GithubOrganizationRuleset YAML (org + selector source of truth)")
	fs.StringVar(&o.org, "org", "", "organization slug (inline mode; ignored when -ruleset is set)")
	fs.StringVar(&o.predicate, "predicate", "", "single predicate for a quick inline check, e.g. is_code (inline mode)")
	fs.BoolVar(&o.asJSON, "json", false, "emit a machine-readable JSON report instead of a table")
	fs.DurationVar(&o.timeout, "timeout", 10*time.Minute, "overall deadline for the scan")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return o, nil
}

// resolvedSelector carries the org and selector regardless of input mode.
type resolvedSelector struct {
	org string
	sel *v1.RepositorySelector
}

func run(args []string) error {
	o, err := parseFlags(args)
	if err != nil {
		return err
	}

	rs, err := resolveSelector(o)
	if err != nil {
		return err
	}
	if rs.org == "" {
		return errors.New("no organization: set -org or provide it in -ruleset")
	}

	client, err := buildClient(o)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()

	rep, err := scan(ctx, client, rs.org, rs.sel)
	if err != nil {
		return err
	}

	if o.asJSON {
		return emitJSON(rep)
	}
	emitTable(rep)
	return nil
}

// resolveSelector loads the selector from the ruleset YAML, or builds a
// one-predicate selector from the inline flags.
func resolveSelector(o *options) (resolvedSelector, error) {
	if o.rulesetYAML != "" {
		raw, err := os.ReadFile(o.rulesetYAML)
		if err != nil {
			return resolvedSelector{}, fmt.Errorf("read ruleset: %w", err)
		}
		var cr v1.GithubOrganizationRuleset
		if err := yaml.Unmarshal(raw, &cr); err != nil {
			return resolvedSelector{}, fmt.Errorf("parse ruleset YAML: %w", err)
		}
		if cr.Spec.RepositorySelector == nil {
			return resolvedSelector{}, errors.New("ruleset has no spec.repositorySelector")
		}
		return resolvedSelector{org: cr.Spec.Organization, sel: cr.Spec.RepositorySelector}, nil
	}

	if o.predicate == "" {
		return resolvedSelector{}, errors.New("inline mode needs -predicate (or use -ruleset)")
	}
	p := v1.RepoPredicate(o.predicate)
	return resolvedSelector{
		org: o.org,
		sel: &v1.RepositorySelector{Match: v1.RepoCondition{Predicate: &p}},
	}, nil
}

// buildClient returns a ghrest.Client authenticated via a static token or a
// GitHub App installation. Mirrors the controller's client: the HTTP transport
// authenticates, so ghrest.Client.Token is left empty in App mode.
func buildClient(o *options) (*ghrest.Client, error) {
	base := strings.TrimRight(o.apiURL, "/")

	switch {
	case o.appID != 0 && o.appKeyFile != "" && o.installID != 0:
		tr, err := ghinstallation.NewKeyFromFile(http.DefaultTransport, o.appID, o.installID, o.appKeyFile)
		if err != nil {
			return nil, fmt.Errorf("app transport: %w", err)
		}
		// ghinstallation needs the App API base to mint tokens on GHES.
		tr.BaseURL = base
		return &ghrest.Client{HTTP: &http.Client{Transport: tr}, BaseURL: base, MaxRetries: 5}, nil

	case o.token != "":
		return &ghrest.Client{HTTP: http.DefaultClient, BaseURL: base, Token: o.token, MaxRetries: 5}, nil

	default:
		return nil, errors.New("no credentials: set -token/GITHUB_TOKEN or -app-id + -app-key + -install-id")
	}
}

// repoResult is one repository's classification in the report.
type repoResult struct {
	Name         string `json:"name"`
	Included     bool   `json:"included"`
	Undetermined bool   `json:"undetermined"`
	Excluded     bool   `json:"excluded"`
	Reason       string `json:"reason,omitempty"` // gather error for undetermined repos
}

// report is the full scan outcome.
type report struct {
	Org          string       `json:"org"`
	Total        int          `json:"total"`
	Matched      int          `json:"matched"`
	Undetermined int          `json:"undetermined"`
	Excluded     int          `json:"excluded"`
	Include      []string     `json:"include"`
	Repos        []repoResult `json:"repos"`
}

// scan gathers facts for every repo in the org and evaluates the selector,
// mirroring the controller's computeTargets: an excluded repo is never
// included; an unclassifiable repo is fail-safe-included (kept in the stricter
// set); otherwise reposelect.Matches decides. A context cancellation is fatal.
func scan(ctx context.Context, client *ghrest.Client, org string, sel *v1.RepositorySelector) (*report, error) {
	g := facts.NewGatherer(client, org)
	repos, err := g.ListRepos(ctx)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}

	excluded := make(map[string]bool, len(sel.Exclude))
	for _, n := range sel.Exclude {
		excluded[n] = true
	}

	rep := &report{Org: org, Total: len(repos)}
	for _, r := range repos {
		res := repoResult{Name: r.Name}
		if excluded[r.Name] {
			res.Excluded = true
			rep.Excluded++
			rep.Repos = append(rep.Repos, res)
			continue
		}
		f, ferr := g.GatherFacts(ctx, r)
		if ferr != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("gather aborted: %w", ctx.Err())
			}
			// Fail-safe: keep the repo in the stricter (included) set.
			res.Undetermined = true
			res.Included = true
			res.Reason = ferr.Error()
			rep.Undetermined++
			rep.Include = append(rep.Include, r.Name)
			rep.Repos = append(rep.Repos, res)
			continue
		}
		if reposelect.Matches(sel.Match, f) {
			res.Included = true
			rep.Matched++
			rep.Include = append(rep.Include, r.Name)
		}
		rep.Repos = append(rep.Repos, res)
	}

	sort.Strings(rep.Include)
	sort.Slice(rep.Repos, func(i, j int) bool { return rep.Repos[i].Name < rep.Repos[j].Name })
	return rep, nil
}

func emitJSON(rep *report) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

func emitTable(rep *report) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "REPOSITORY\tINCLUDED\tNOTE\n")
	for _, r := range rep.Repos {
		note := ""
		switch {
		case r.Excluded:
			note = "excluded (carve-out)"
		case r.Undetermined:
			note = "UNDETERMINED → fail-safe included"
		}
		fmt.Fprintf(tw, "%s\t%v\t%s\n", r.Name, r.Included, note)
	}
	tw.Flush()
	fmt.Printf("\norg=%s total=%d matched=%d undetermined=%d excluded=%d included=%d\n",
		rep.Org, rep.Total, rep.Matched, rep.Undetermined, rep.Excluded, len(rep.Include))
	fmt.Printf("include=[%s]\n", strings.Join(rep.Include, ", "))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt64(key string) int64 {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	var n int64
	_, _ = fmt.Sscan(v, &n)
	return n
}
