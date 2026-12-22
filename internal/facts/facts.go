// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// Package facts gathers the read-only, per-repository signals a repository
// selector classifies a repository on: whether it is code, whether a dependency
// updater is configured, its GitHub Advanced Security / secret-scanning state,
// whether CodeQL code scanning is configured and functional, and any number of
// operator-configured file probes (see Config).
//
// Everything here is read-only I/O against the GitHub (Enterprise Server) REST
// API via go-github, plus the pure predicates that interpret the responses. The
// policy layer (which repositories a selector targets) lives in
// internal/reposelect.
//
// Error contract, uniform across every probe: a genuine 404 means "absent" (a
// definite false). Any other error (403, 5xx, rate limit, transport, ...) is
// returned so the caller can treat the repository as undetermined and apply its
// fail-safe fallback, rather than silently reading "unknown" as "no".
package facts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-github/v93/github"
)

// RepoFacts is the read-only state gathered for one repository. Only the facts
// requested via Need are populated; the rest stay false.
type RepoFacts struct {
	Name             string `json:"name"`
	Archived         bool   `json:"archived"`
	IsCode           bool   `json:"is_code"`
	HasDepUpdater    bool   `json:"has_dep_updater"`
	SecretScanningOn bool   `json:"secret_scanning_on"`
	GHASEnabled      bool   `json:"ghas_enabled"`
	CodeQLEnabled    bool   `json:"codeql_enabled"`
	// Custom holds the result of each requested custom probe, keyed by probe name.
	Custom map[string]bool `json:"custom,omitzero"`
}

// Need selects which facts GatherFacts collects. Each costs API calls (except
// Archived, which comes free with the listing), so callers ask only for what
// their selector references. Use NeedAll to gather everything.
type Need struct {
	IsCode              bool
	DepUpdater          bool
	SecurityAndAnalysis bool // GHAS + secret scanning
	CodeQL              bool
	Custom              []string // probe names
}

// NeedAll requests every built-in fact and every configured probe.
func NeedAll(cfg Config) Need {
	n := Need{IsCode: true, DepUpdater: true, SecurityAndAnalysis: true, CodeQL: true}
	for _, p := range cfg.Probes {
		n.Custom = append(n.Custom, p.Name)
	}
	return n
}

// Gatherer probes the repositories of one organization.
type Gatherer struct {
	client  *github.Client
	org     string
	cfg     Config
	nonCode map[string]bool
}

// NewGatherer builds a Gatherer for one org. cfg should already be validated
// (LoadConfig / ParseConfig do this).
func NewGatherer(client *github.Client, org string, cfg Config) *Gatherer {
	nonCode := make(map[string]bool, len(cfg.NonCodeLanguages))
	for _, l := range cfg.NonCodeLanguages {
		nonCode[l] = true
	}
	return &Gatherer{client: client, org: org, cfg: cfg, nonCode: nonCode}
}

// ListRepos pages through all repositories of the org (Metadata: read).
func (g *Gatherer) ListRepos(ctx context.Context) ([]*github.Repository, error) {
	opts := &github.RepositoryListByOrgOptions{ListOptions: github.ListOptions{PerPage: 100}}
	var all []*github.Repository
	for {
		repos, resp, err := g.client.Repositories.ListByOrg(ctx, g.org, opts)
		if err != nil {
			return nil, fmt.Errorf("list repositories of %s: %w", g.org, err)
		}
		all = append(all, repos...)
		if resp == nil || resp.NextPage == 0 {
			return all, nil
		}
		opts.Page = resp.NextPage
	}
}

// GatherFacts collects the requested facts for one repository. Any error means
// the repository could not be classified safely (see the package error contract).
func (g *Gatherer) GatherFacts(ctx context.Context, r *github.Repository, need Need) (RepoFacts, error) {
	name := r.GetName()
	f := RepoFacts{Name: name, Archived: r.GetArchived()}

	if need.IsCode {
		langs, _, err := g.client.Repositories.ListLanguages(ctx, g.org, name)
		if err != nil {
			// Even a 404 is unexpected for a listed repository; never guess.
			return f, fmt.Errorf("languages: %w", err)
		}
		f.IsCode = g.isCode(langs)
	}

	if need.SecurityAndAnalysis {
		// On some GHES versions/endpoints, or without sufficient permissions, the
		// block is omitted. A nil block is indistinguishable from "everything
		// disabled", which would silently relax coverage, so fail instead.
		sa := r.GetSecurityAndAnalysis()
		if sa == nil {
			return f, fmt.Errorf("security_and_analysis is absent for %q: the repository listing did not return it; "+
				"verify the credentials can read security settings and that this GitHub version populates the field", name)
		}
		f.GHASEnabled = sa.GetAdvancedSecurity().GetStatus() == "enabled"
		f.SecretScanningOn = sa.GetSecretScanning().GetStatus() == "enabled"
	}

	if need.DepUpdater {
		has, err := g.hasDepUpdater(ctx, name)
		if err != nil {
			return f, fmt.Errorf("dep-updater probe: %w", err)
		}
		f.HasDepUpdater = has
	}

	if need.CodeQL {
		cq, err := g.hasCodeQL(ctx, name)
		if err != nil {
			return f, fmt.Errorf("codeql probe: %w", err)
		}
		f.CodeQLEnabled = cq
	}

	for _, pn := range need.Custom {
		p, ok := g.cfg.Probe(pn)
		if !ok {
			return f, fmt.Errorf("custom probe %q is not configured", pn)
		}
		v, err := g.evalProbe(ctx, name, p)
		if err != nil {
			return f, fmt.Errorf("custom probe %q: %w", pn, err)
		}
		if f.Custom == nil {
			f.Custom = make(map[string]bool, len(need.Custom))
		}
		f.Custom[pn] = v
	}

	return f, nil
}

// IsNotFound reports whether err is a genuine GitHub 404.
func IsNotFound(err error) bool {
	if er, ok := errors.AsType[*github.ErrorResponse](err); ok {
		return er.Response != nil && er.Response.StatusCode == http.StatusNotFound
	}
	return false
}

// isCode reports whether the detected languages include at least one language
// outside the configured non-code set.
func (g *Gatherer) isCode(languages map[string]int) bool {
	for lang, n := range languages {
		if n > 0 && !g.nonCode[lang] {
			return true
		}
	}
	return false
}

// hasCodeQL reports whether CodeQL code scanning is configured AND functional,
// via either mechanism GitHub offers:
//
//	default setup:  code-scanning/default-setup state != "not-configured".
//	                GitHub runs it itself, so a configured state is accepted.
//	advanced setup: a .github/workflows/*codeql* workflow file. A file can be
//	                disabled, broken, or never-run, so at least one recorded
//	                code-scanning analysis made by CodeQL is additionally
//	                required. Analyses from other tools (e.g. a Semgrep SARIF
//	                upload) do not count.
func (g *Gatherer) hasCodeQL(ctx context.Context, repo string) (bool, error) {
	ds, _, err := g.client.CodeScanning.GetDefaultSetupConfiguration(ctx, g.org, repo)
	switch {
	case err == nil:
		if st := ds.GetState(); st != "" && st != "not-configured" {
			return true, nil
		}
	case IsNotFound(err):
		// No default setup; fall through to advanced setup.
	default:
		return false, err
	}

	names, err := g.listFiles(ctx, repo, ".github/workflows")
	switch {
	case IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	case !slices.ContainsFunc(names, isCodeQLWorkflowName):
		return false, nil
	}

	analyses, err := g.listCodeQLAnalyses(ctx, repo)
	switch {
	case err == nil:
		return slices.ContainsFunc(analyses, isCodeQLAnalysis), nil
	case IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}

// listCodeQLAnalyses returns at most one analysis made by CodeQL. go-github's
// AnalysesListOptions has no tool_name filter, so the request is built by hand.
func (g *Gatherer) listCodeQLAnalyses(ctx context.Context, repo string) ([]*github.ScanningAnalysis, error) {
	u := fmt.Sprintf("repos/%v/%v/code-scanning/analyses?tool_name=CodeQL&per_page=1",
		url.PathEscape(g.org), url.PathEscape(repo))
	req, err := g.client.NewRequest(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	var analyses []*github.ScanningAnalysis
	if _, err := g.client.Do(req, &analyses); err != nil {
		return nil, err
	}
	return analyses, nil
}

// isCodeQLAnalysis double-checks the tool, in case a server ignores tool_name.
func isCodeQLAnalysis(a *github.ScanningAnalysis) bool {
	return strings.EqualFold(a.GetTool().GetName(), "CodeQL")
}

// isCodeQLWorkflowName reports whether a workflow filename signals a CodeQL workflow.
func isCodeQLWorkflowName(name string) bool {
	return strings.Contains(strings.ToLower(name), "codeql")
}

// listFiles returns the names of the regular files in a directory. A path that
// is a file rather than a directory yields no names.
func (g *Gatherer) listFiles(ctx context.Context, repo, dir string) ([]string, error) {
	_, entries, _, err := g.client.Repositories.GetContents(ctx, g.org, repo, dir, nil)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		// Skip subdirectories/symlinks/submodules: a "codeql" directory is not a workflow.
		if e.GetType() == "file" {
			names = append(names, e.GetName())
		}
	}
	return names, nil
}

// depUpdaterCandidates lists the config paths that signal a dependency updater.
// Renovate reads its config from several filenames in the root and .github/;
// missing one silently misclassifies a Renovate repo.
var depUpdaterCandidates = []string{
	".github/dependabot.yml",
	".github/dependabot.yaml",
	"renovate.json",
	"renovate.json5",
	".github/renovate.json",
	".github/renovate.json5",
	".renovaterc",
	".renovaterc.json",
	".renovaterc.json5",
}

// hasDepUpdater probes for Dependabot or Renovate configuration (Contents: read).
func (g *Gatherer) hasDepUpdater(ctx context.Context, repo string) (bool, error) {
	for _, p := range depUpdaterCandidates {
		_, _, _, err := g.client.Repositories.GetContents(ctx, g.org, repo, p, nil)
		switch {
		case err == nil:
			return true, nil
		case IsNotFound(err):
			continue
		default:
			return false, err
		}
	}
	return false, nil
}

// evalProbe runs one configured file probe.
func (g *Gatherer) evalProbe(ctx context.Context, repo string, p Probe) (bool, error) {
	file, _, _, err := g.client.Repositories.GetContents(ctx, g.org, repo, p.Path, nil)
	switch {
	case IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	case file == nil || file.GetType() != "file":
		return false, nil // a directory (or submodule/symlink) is not the file
	case p.JSONPath == "":
		return true, nil
	}
	// GetContent errors when the body is not delivered inline (e.g. > 1 MB,
	// encoding "none"). That is "could not determine", not "absent".
	content, err := file.GetContent()
	if err != nil {
		return false, fmt.Errorf("read %s: %w", p.Path, err)
	}
	return jsonPathEquals([]byte(content), p.JSONPath, p.Equals), nil
}

// jsonPathEquals reports whether the value at the dot-separated path in doc
// equals want. Malformed JSON or a missing path is false.
func jsonPathEquals(doc []byte, path string, want json.RawMessage) bool {
	var cur any
	if err := json.Unmarshal(doc, &cur); err != nil {
		return false
	}
	for seg := range strings.SplitSeq(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return false
			}
			cur = node[i]
		default:
			return false
		}
	}
	var w any
	if err := json.Unmarshal(want, &w); err != nil {
		return false
	}
	return reflect.DeepEqual(cur, w)
}
