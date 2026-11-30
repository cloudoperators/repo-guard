// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// Package facts gathers the read-only, per-repository signals a ruleset
// repository-selector classifies a repo on: whether it is bespoke code, whether a
// dependency updater is configured, its GitHub Advanced Security / secret-scanning
// state, whether SAP's Hyperspace review bot is active, and whether CodeQL code
// scanning is both configured AND functional.
//
// Everything here is read-only I/O against the GitHub (Enterprise Server) REST
// API plus the pure predicates that interpret the responses. The policy layer
// (which repos each ruleset targets) and the ruleset writes live elsewhere; this
// package knows only how to answer "what is true about this repo?".
//
// Error contract (uniform across every probe): a genuine 404 means "absent" — a
// definite false. Any other error (403 / 5xx / unknown) is returned unresolved so
// the caller can apply its fail-safe fallback rather than silently treating
// "unknown" as "no". GatherFacts additionally hard-fails on signals it must not
// guess at (a languages-call failure, or an absent security_and_analysis block).
//
// Ported from ruleset-reconciler's internal/facts. The only change from the
// original is the REST client import: it now uses repo-guard's internal/ghrest.
package facts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	gh "github.com/cloudoperators/repo-guard/internal/ghrest"
)

// RepoFacts is the read-only state gathered per repository. Populating it costs
// API calls; the selector decides on it without further I/O. The JSON tags match
// the original on-disk cache format and the predicate names in reposelect.
type RepoFacts struct {
	Name             string `json:"name"`
	Archived         bool   `json:"archived"`
	IsCode           bool   `json:"is_code"`            // real programming language dominates (see isCode)
	HasDepUpdater    bool   `json:"has_dep_updater"`    // Dependabot version/security updates OR Renovate
	SecretScanningOn bool   `json:"secret_scanning_on"` // GitHub secret scanning enabled
	GHASEnabled      bool   `json:"ghas_enabled"`       // GitHub Advanced Security enabled
	HyperspaceBot    bool   `json:"hyperspace_bot"`     // SAP Hyperspace PR review bot enabled (see hyperspaceBot)
	CodeQLEnabled    bool   `json:"codeql_enabled"`     // CodeQL code scanning configured (default or advanced setup; see hasCodeQL)
}

// Repo is the raw org-repos listing shape the gather consumes. ListRepos returns
// these; GatherFacts turns each into a RepoFacts.
type Repo struct {
	Name                string `json:"name"`
	Archived            bool   `json:"archived"`
	LanguagesURL        string `json:"languages_url"`
	SecurityAndAnalysis *struct {
		AdvancedSecurity *struct {
			Status string `json:"status"`
		} `json:"advanced_security"`
		SecretScanning *struct {
			Status string `json:"status"`
		} `json:"secret_scanning"`
	} `json:"security_and_analysis"`
}

// Gatherer probes one org's repositories. It wraps the shared *gh.Client (auth,
// retry/backoff, Do) with the org it is scoped to, which is built into every
// request path. Go does not allow methods on an imported type, hence the wrapper.
type Gatherer struct {
	*gh.Client
	Org string // org this gatherer is scoped to; built into request paths
}

// NewGatherer builds a Gatherer for one org from a shared GitHub client.
func NewGatherer(c *gh.Client, org string) *Gatherer {
	return &Gatherer{Client: c, Org: org}
}

// ListRepos pages through the org's repositories (Metadata: read).
func (g *Gatherer) ListRepos(ctx context.Context) ([]Repo, error) {
	var all []Repo
	for page := 1; ; page++ {
		var batch []Repo
		path := fmt.Sprintf("/orgs/%s/repos?per_page=100&page=%d", url.PathEscape(g.Org), page)
		if err := g.Do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		all = append(all, batch...)
	}
	return all, nil
}

// GatherFacts collects the read-only signals for one repo. It returns an error
// only for failures that make classification UNSAFE to guess at — specifically a
// languages-call failure, or a security_and_analysis block that is absent when it
// must be present (see below). Coverage-probe failures that cannot be resolved to
// a definite yes/no are surfaced via the returned error too, so the caller can
// apply the fail-safe fallback rather than silently treating "unknown" as "no".
func (g *Gatherer) GatherFacts(ctx context.Context, r Repo) (RepoFacts, error) {
	f := RepoFacts{Name: r.Name, Archived: r.Archived}

	// Languages -> isCode. A failure here is not safe to guess at.
	var langs map[string]int
	path := fmt.Sprintf("/repos/%s/%s/languages", url.PathEscape(g.Org), url.PathEscape(r.Name))
	if err := g.Do(ctx, http.MethodGet, path, nil, &langs); err != nil {
		return f, fmt.Errorf("languages: %w", err)
	}
	f.IsCode = isCode(langs)

	// GHAS + secret scanning come off the repo object's security_and_analysis
	// block. On some GHES versions/endpoints this block is omitted entirely; a
	// nil block is INDISTINGUISHABLE from "everything disabled", which would
	// silently relax coverage. So we hard-fail rather than assume: the operator
	// must confirm the field is populated (correct endpoint/permissions) before
	// the tool will trust it.
	sa := r.SecurityAndAnalysis
	if sa == nil {
		return f, fmt.Errorf("security_and_analysis is absent for %q — the repo listing did not return it; "+
			"verify the token has security-read/admin and that this GHES populates the field (see docs), "+
			"as a nil block cannot be safely treated as 'disabled'", r.Name)
	}
	if sa.AdvancedSecurity != nil {
		f.GHASEnabled = sa.AdvancedSecurity.Status == "enabled"
	}
	if sa.SecretScanning != nil {
		f.SecretScanningOn = sa.SecretScanning.Status == "enabled"
	}

	// Dependency updater and Hyperspace: a genuine 404 means "config absent" (a
	// definite false); any other error means "could not determine" and is
	// propagated so the caller applies the fail-safe fallback.
	has, err := g.hasDepUpdater(ctx, r.Name)
	if err != nil {
		return f, fmt.Errorf("dep-updater probe: %w", err)
	}
	f.HasDepUpdater = has

	hs, err := g.hyperspaceBot(ctx, r.Name)
	if err != nil {
		return f, fmt.Errorf("hyperspace probe: %w", err)
	}
	f.HyperspaceBot = hs

	// The coverage predicate is `has_dep_updater AND (codeql OR hyperspace)`, so
	// when Hyperspace already covers the repo the CodeQL value cannot change the
	// outcome. hasCodeQL's advanced-setup path now makes an extra analyses call
	// to prove CodeQL actually ran; skip that cost whenever Hyperspace already
	// satisfies the OR. CodeQLEnabled is left false (not evaluated) — coverage is
	// carried by HyperspaceBot.
	if !hs {
		cq, err := g.hasCodeQL(ctx, r.Name)
		if err != nil {
			return f, fmt.Errorf("codeql probe: %w", err)
		}
		f.CodeQLEnabled = cq
	}

	return f, nil
}

// nonCodeLanguages are GitHub "languages" that do not, on their own, make a repo
// "real custom/bespoke software". A repo whose detected languages are entirely
// within this set is treated as non-code (docs, config, IaC-only, data).
//
// Shell and Jupyter Notebook are intentionally here: deployment/config repos are
// mostly YAML (which GitHub's linguist does NOT report as a language at all), so
// their only *detected* languages are often leftover shell glue scripts or
// notebooks. Counting those as "code" misclassifies a pure deployment repo (e.g.
// greenhouse-deployment: Shell+Smarty+Makefile) as bespoke software. A repo that
// is genuinely a shell tool is the rare exception; carve it in via the ruleset
// `exclude`/include mechanism rather than treating all shell as code.
var nonCodeLanguages = map[string]bool{
	"Markdown": true, "Text": true, "HTML": true, "CSS": true,
	"YAML": true, "JSON": true, "TOML": true, "XML": true, "CSV": true,
	"Dockerfile": true, "HCL": true, "Makefile": true, "Jsonnet": true,
	"Mustache": true, "Smarty": true, "Gherkin": true, "reStructuredText": true,
	"Shell": true, "Jupyter Notebook": true,
}

// isCode returns true if the repository's detected languages include at least one
// real programming language (i.e. something outside nonCodeLanguages).
func isCode(languages map[string]int) bool {
	for lang, bytesN := range languages {
		if bytesN <= 0 {
			continue
		}
		if !nonCodeLanguages[lang] {
			return true
		}
	}
	return false
}

// hasCodeQL reports whether CodeQL code scanning is configured AND functional
// for the repo, via EITHER mechanism GitHub offers:
//
//	default setup: GET .../code-scanning/default-setup -> state != "not-configured".
//	               GitHub reports the setup itself, so a configured state is a
//	               genuine liveness signal (it will run) — accepted as-is.
//	advanced setup: a .github/workflows/*codeql* workflow file. A workflow FILE
//	               can exist while being disabled, broken, or never-run, so file
//	               presence alone is NOT trusted: we additionally require that at
//	               least one real analysis exists (GET .../code-scanning/analyses).
//
// The advanced-setup analyses call is the expensive path; GatherFacts gates it so
// it only runs when Hyperspace does not already cover the repo (the predicate's
// OR short-circuits).
//
// Consistent with the other probes: a genuine 404 means "absent" (definite false);
// any other error (403/5xx/unknown) is returned so the caller applies the fail-safe
// fallback (keep current membership) rather than silently treating "unknown" as "no".
func (g *Gatherer) hasCodeQL(ctx context.Context, repo string) (bool, error) {
	// (a) Default setup.
	var ds struct {
		State string `json:"state"`
	}
	dsPath := fmt.Sprintf("/repos/%s/%s/code-scanning/default-setup", url.PathEscape(g.Org), url.PathEscape(repo))
	switch err := g.Do(ctx, http.MethodGet, dsPath, nil, &ds); {
	case err == nil:
		if ds.State != "" && ds.State != "not-configured" {
			return true, nil
		}
		// configured==not-configured: fall through to the advanced-setup check.
	case gh.IsNotFound(err):
		// endpoint/repo has no default setup; fall through.
	default:
		return false, err
	}

	// (b) Advanced setup: look for a *codeql* workflow file.
	names, err := g.listDir(ctx, repo, ".github/workflows")
	switch {
	case err == nil:
		if !slices.ContainsFunc(names, isCodeQLWorkflowName) {
			return false, nil // no codeql workflow => no advanced-setup CodeQL
		}
		// A codeql workflow file is present, but a file can be disabled, broken,
		// or never-run. Require proof it actually ran: >=1 code-scanning analysis.
		return g.hasCodeScanningAnalysis(ctx, repo)
	case gh.IsNotFound(err):
		return false, nil // no workflows dir => no advanced-setup CodeQL
	default:
		return false, err
	}
}

// hasCodeScanningAnalysis reports whether the repo has at least one code-scanning
// analysis on record — i.e. CodeQL has actually run, not merely been configured.
// Reachable with Code scanning alerts: read (no admin:repo_hook required for a
// GitHub App). A genuine 404 means "no analyses / scanning not set up" (definite
// false); 403 (not enabled / insufficient scope) and any other error are returned
// so GatherFacts applies the fail-safe fallback instead of dropping the repo.
func (g *Gatherer) hasCodeScanningAnalysis(ctx context.Context, repo string) (bool, error) {
	// per_page=1: we only need existence, not the list.
	var analyses []json.RawMessage
	path := fmt.Sprintf("/repos/%s/%s/code-scanning/analyses?per_page=1", url.PathEscape(g.Org), url.PathEscape(repo))
	switch err := g.Do(ctx, http.MethodGet, path, nil, &analyses); {
	case err == nil:
		return len(analyses) > 0, nil
	case gh.IsNotFound(err):
		return false, nil // no analyses on this repo
	default:
		return false, err // 403/5xx/unknown -> fail-safe (caller keeps in scope)
	}
}

// isCodeQLWorkflowName reports whether a workflow filename signals a CodeQL
// analysis workflow. Pure and testable; a lowercase "codeql" substring match
// catches codeql.yml, codeql-analysis.yaml, CodeQL.yml, etc.
func isCodeQLWorkflowName(name string) bool {
	return strings.Contains(strings.ToLower(name), "codeql")
}

// listDir returns the entry names of a directory via the Contents API
// (Contents: read). A non-directory path or a missing path surfaces as an error
// (IsNotFound for a genuine 404), matching the other probes' error contract.
// Only file entries are returned: a subdirectory named like a workflow (e.g. a
// "codeql" directory) must not be mistaken for a workflow file by hasCodeQL.
func (g *Gatherer) listDir(ctx context.Context, repo, dirPath string) ([]string, error) {
	var entries []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	path := fmt.Sprintf("/repos/%s/%s/contents/%s", url.PathEscape(g.Org), url.PathEscape(repo), dirPath)
	if err := g.Do(ctx, http.MethodGet, path, nil, &entries); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Type != "file" {
			continue // skip subdirectories/symlinks/submodules; probes want files
		}
		names = append(names, e.Name)
	}
	return names, nil
}

// hasDepUpdater detects a dependency updater by probing for its config file.
// Dependabot: .github/dependabot.yml ; Renovate: renovate.json / .renovaterc*
// (Contents: read). A genuine 404 on a candidate means "not this one"; any other
// error is returned so the caller does not mistake a transient failure for
// "absent".
func (g *Gatherer) hasDepUpdater(ctx context.Context, repo string) (bool, error) {
	for _, p := range depUpdaterCandidates() {
		path := fmt.Sprintf("/repos/%s/%s/contents/%s", url.PathEscape(g.Org), url.PathEscape(repo), p)
		err := g.Do(ctx, http.MethodGet, path, nil, nil)
		switch {
		case err == nil:
			return true, nil
		case gh.IsNotFound(err):
			continue // this candidate absent; try the next
		default:
			return false, err // transient/auth error: cannot conclude "absent"
		}
	}
	return false, nil
}

// depUpdaterCandidates lists the config paths that signal a dependency updater.
// Pure (the domain knowledge), separated from the I/O probe loop. Renovate reads
// its config from several filenames in both the repo root and `.github/` (and
// `.renovaterc*` variants), so all of those must be probed — missing one (e.g.
// `.github/renovate.json5`) silently misclassifies a Renovate repo as having no
// updater. See Renovate's "configuration-options" / config file resolution.
func depUpdaterCandidates() []string {
	return []string{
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
}

// hyperspaceBot reports whether SAP's Hyperspace PR review bot is active on the
// repo. Hyperspace is configured by a `.hyperspace/` directory; the bot performs
// automated review only when `.hyperspace/pull_request_bot.json` sets
// features.review.auto_generate_review = true. A config that only summarizes does
// not count as coverage. A genuine 404 (no config) => false; any other error is
// returned so the caller can apply the fail-safe fallback.
func (g *Gatherer) hyperspaceBot(ctx context.Context, repo string) (bool, error) {
	raw, err := g.getFileContent(ctx, repo, ".hyperspace/pull_request_bot.json")
	switch {
	case err == nil:
		return hyperspaceReviewEnabled(raw), nil
	case gh.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}

// hyperspaceReviewEnabled parses a .hyperspace/pull_request_bot.json body and
// reports whether automated review is on. Pure and testable; returns false on
// malformed input (safe default).
func hyperspaceReviewEnabled(raw []byte) bool {
	var cfg struct {
		Features struct {
			Review struct {
				AutoGenerateReview bool `json:"auto_generate_review"`
			} `json:"review"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false
	}
	return cfg.Features.Review.AutoGenerateReview
}

// getFileContent fetches and decodes a single file via the Contents API
// (Contents: read). Returns an error if the path is missing or is not a file.
func (g *Gatherer) getFileContent(ctx context.Context, repo, filePath string) ([]byte, error) {
	var resp struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	path := fmt.Sprintf("/repos/%s/%s/contents/%s", url.PathEscape(g.Org), url.PathEscape(repo), filePath)
	if err := g.Do(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Type != "file" {
		return nil, fmt.Errorf("%s is not a file (type=%q)", filePath, resp.Type)
	}
	if resp.Encoding == "base64" {
		// GitHub wraps base64 content at 60 cols; StdEncoding needs newlines stripped.
		return base64.StdEncoding.DecodeString(strings.ReplaceAll(resp.Content, "\n", ""))
	}
	if resp.Encoding == "none" {
		// Files >1MB return content:"" encoding:"none"; the Contents API can't
		// deliver the body. Treat as unreadable rather than empty (which would be
		// silently mis-parsed as "review disabled").
		return nil, fmt.Errorf("%s too large for Contents API (encoding=none)", filePath)
	}
	return []byte(resp.Content), nil
}
