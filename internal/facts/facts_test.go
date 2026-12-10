// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package facts

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gh "github.com/cloudoperators/repo-guard/internal/ghrest"
)

func TestIsCode(t *testing.T) {
	cases := []struct {
		name  string
		langs map[string]int
		want  bool
	}{
		{"empty", map[string]int{}, false},
		{"docs only", map[string]int{"Markdown": 5000, "YAML": 200}, false},
		{"iac only", map[string]int{"HCL": 9000, "Dockerfile": 100}, false},
		{"go repo", map[string]int{"Go": 40000, "Makefile": 300}, true},
		{"mixed with code", map[string]int{"Markdown": 100000, "Python": 50}, true},
		{"zero-byte code ignored", map[string]int{"Go": 0, "YAML": 500}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCode(tc.langs); got != tc.want {
				t.Fatalf("isCode(%v) = %v, want %v", tc.langs, got, tc.want)
			}
		})
	}
}

func TestIsCodeQLWorkflowName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"codeql.yml", true},
		{"codeql.yaml", true},
		{"codeql-analysis.yml", true},
		{"CodeQL.yml", true},
		{"my-CODEQL-scan.yaml", true},
		{"ci.yml", false},
		{"checks.yaml", false},
		{"security.yml", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isCodeQLWorkflowName(tc.name); got != tc.want {
			t.Errorf("isCodeQLWorkflowName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHyperspaceReviewEnabled(t *testing.T) {
	// Verbatim from the real example: pm-manual/.hyperspace/pull_request_bot.json
	realExample := []byte(`{
  "$schema": "https://devops-insights-pr-bot.cfapps.eu10-004.hana.ondemand.com/schema/pull_request_bot.json",
  "features": {
    "control_panel": false,
    "summarize": { "auto_generate_summary": true },
    "review": { "auto_generate_review": true, "auto_run_on_draft_pr": true }
  }
}`)
	reviewOff := []byte(`{"features":{"review":{"auto_generate_review":false}}}`)
	summarizeOnly := []byte(`{"features":{"summarize":{"auto_generate_summary":true}}}`)

	cases := []struct {
		name string
		raw  []byte
		want bool
	}{
		{"real example (review on)", realExample, true},
		{"review explicitly off", reviewOff, false},
		{"summarize only, no review", summarizeOnly, false},
		{"empty object", []byte(`{}`), false},
		{"malformed json", []byte(`not json`), false},
		{"empty bytes", []byte(``), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hyperspaceReviewEnabled(tc.raw); got != tc.want {
				t.Fatalf("hyperspaceReviewEnabled(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// --- CodeQL functional-liveness probe -------------------------------------
//
// These exercise the HTTP behavior of hasCodeQL (default setup vs advanced
// setup) and the analyses liveness check that closes the
// workflow-present-but-never-ran gap. The server routes by path; each case
// supplies the responses for the endpoints that case reaches.

// codeqlTestServer builds a Gatherer pointed at an httptest server. The handler
// routes the three endpoints hasCodeQL may touch:
//   - /code-scanning/default-setup
//   - /contents/.github/workflows   (listDir)
//   - /code-scanning/analyses
//
// A route left nil responds 404 (genuine "absent").
func codeqlTestServer(t *testing.T, defaultSetup, workflows, analyses http.HandlerFunc) (*Gatherer, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/code-scanning/default-setup"):
			if defaultSetup != nil {
				defaultSetup(w, r)
				return
			}
		case strings.HasSuffix(r.URL.Path, "/code-scanning/analyses"):
			if analyses != nil {
				analyses(w, r)
				return
			}
		case strings.Contains(r.URL.Path, "/contents/.github/workflows"):
			if workflows != nil {
				workflows(w, r)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	// MaxRetries 1 keeps the 403/5xx retry path fast: backoff is whole-seconds
	// (1<<(attempt-1)), so one retry costs ~1s vs ~31s at the default of 5.
	g := &Gatherer{Client: &gh.Client{HTTP: srv.Client(), BaseURL: srv.URL, MaxRetries: 1}, Org: "acme"}
	return g, srv.Close
}

func jsonHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// A workflows dir containing a codeql workflow file (Contents API list form).
const workflowsWithCodeQL = `[{"name":"ci.yml","type":"file"},{"name":"codeql.yml","type":"file"}]`
const workflowsNoCodeQL = `[{"name":"ci.yml","type":"file"},{"name":"release.yaml","type":"file"}]`

func TestHasCodeQL_DefaultSetupConfigured(t *testing.T) {
	// Default setup "configured" is accepted as-is; analyses must NOT be consulted.
	analysesHit := false
	g, done := codeqlTestServer(t,
		jsonHandler(200, `{"state":"configured"}`),
		jsonHandler(200, workflowsWithCodeQL),
		func(w http.ResponseWriter, r *http.Request) { analysesHit = true; w.WriteHeader(200) })
	defer done()
	got, err := g.hasCodeQL(context.Background(), "repo")
	if err != nil || !got {
		t.Fatalf("default-setup configured: got (%v,%v), want (true,nil)", got, err)
	}
	if analysesHit {
		t.Errorf("analyses endpoint must not be called when default setup is configured")
	}
}

func TestHasCodeQL_AdvancedSetupWithAnalysis(t *testing.T) {
	// No default setup, a codeql workflow present, AND >=1 analysis => functional.
	g, done := codeqlTestServer(t,
		jsonHandler(200, `{"state":"not-configured"}`),
		jsonHandler(200, workflowsWithCodeQL),
		jsonHandler(200, `[{"id":1}]`))
	defer done()
	got, err := g.hasCodeQL(context.Background(), "repo")
	if err != nil || !got {
		t.Fatalf("advanced setup with analysis: got (%v,%v), want (true,nil)", got, err)
	}
}

func TestHasCodeQL_WorkflowPresentButNeverRan(t *testing.T) {
	// The gap this change closes: a codeql workflow file exists but zero analyses
	// (empty list) => NOT functional => false.
	g, done := codeqlTestServer(t,
		jsonHandler(200, `{"state":"not-configured"}`),
		jsonHandler(200, workflowsWithCodeQL),
		jsonHandler(200, `[]`))
	defer done()
	got, err := g.hasCodeQL(context.Background(), "repo")
	if err != nil || got {
		t.Fatalf("workflow present but never ran: got (%v,%v), want (false,nil)", got, err)
	}
}

func TestHasCodeQL_AnalysesNotFoundIsFalse(t *testing.T) {
	// A genuine 404 from analyses means "no analyses" => definite false, no error.
	g, done := codeqlTestServer(t,
		jsonHandler(200, `{"state":"not-configured"}`),
		jsonHandler(200, workflowsWithCodeQL),
		nil) // 404
	defer done()
	got, err := g.hasCodeQL(context.Background(), "repo")
	if err != nil || got {
		t.Fatalf("analyses 404: got (%v,%v), want (false,nil)", got, err)
	}
}

func TestHasCodeQL_AnalysesForbiddenFailsSafe(t *testing.T) {
	// 403 (scanning not enabled / insufficient scope) is NOT "absent": it must
	// surface as an error so GatherFacts keeps the repo in scope (fail-safe).
	g, done := codeqlTestServer(t,
		jsonHandler(200, `{"state":"not-configured"}`),
		jsonHandler(200, workflowsWithCodeQL),
		jsonHandler(403, `{"message":"forbidden"}`))
	defer done()
	_, err := g.hasCodeQL(context.Background(), "repo")
	if err == nil {
		t.Fatalf("analyses 403 must return an error (fail-safe), got nil")
	}
	// It must NOT be mistaken for a 404 ("absent"): IsNotFound stays false so
	// GatherFacts applies the fail-safe fallback rather than dropping the repo.
	if gh.IsNotFound(err) {
		t.Errorf("403 must not be classified as not-found: %v", err)
	}
}

func TestHasCodeQL_NoWorkflowIsFalse(t *testing.T) {
	// No default setup and no codeql workflow => false, and analyses must not be hit.
	analysesHit := false
	g, done := codeqlTestServer(t,
		jsonHandler(200, `{"state":"not-configured"}`),
		jsonHandler(200, workflowsNoCodeQL),
		func(w http.ResponseWriter, r *http.Request) { analysesHit = true; w.WriteHeader(200) })
	defer done()
	got, err := g.hasCodeQL(context.Background(), "repo")
	if err != nil || got {
		t.Fatalf("no codeql workflow: got (%v,%v), want (false,nil)", got, err)
	}
	if analysesHit {
		t.Errorf("analyses must not be called when no codeql workflow is present")
	}
}

// TestGatherFactsHyperspaceGateSkipsCodeQL proves the predicate's OR short-circuit
// is honored at the probe layer: when Hyperspace covers the repo, GatherFacts must
// NOT make the (expensive) CodeQL calls. The codeql endpoints are wired as
// tripwires that fail the test if hit.
func TestGatherFactsHyperspaceGateSkipsCodeQL(t *testing.T) {
	codeqlHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/languages"):
			_, _ = io.WriteString(w, `{"Go":1000}`) // is_code = true
		case strings.Contains(r.URL.Path, "/contents/.hyperspace/pull_request_bot.json"):
			// Contents API returns base64; auto_generate_review:true => covered.
			body := base64.StdEncoding.EncodeToString([]byte(`{"features":{"review":{"auto_generate_review":true}}}`))
			_, _ = io.WriteString(w, `{"type":"file","encoding":"base64","content":"`+body+`"}`)
		case strings.Contains(r.URL.Path, "/code-scanning/"):
			codeqlHit = true
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound) // dep-updater candidates etc. => absent
		}
	}))
	defer srv.Close()
	g := &Gatherer{Client: &gh.Client{HTTP: srv.Client(), BaseURL: srv.URL, MaxRetries: 1}, Org: "acme"}

	sa := &struct {
		AdvancedSecurity *struct {
			Status string `json:"status"`
		} `json:"advanced_security"`
		SecretScanning *struct {
			Status string `json:"status"`
		} `json:"secret_scanning"`
	}{}
	f, err := g.GatherFacts(context.Background(), Repo{Name: "repo", SecurityAndAnalysis: sa})
	if err != nil {
		t.Fatalf("GatherFacts: %v", err)
	}
	if !f.HyperspaceBot {
		t.Fatalf("expected HyperspaceBot=true")
	}
	if f.CodeQLEnabled {
		t.Errorf("CodeQLEnabled must stay false (not evaluated) when hyperspace covers the repo")
	}
	if codeqlHit {
		t.Errorf("CodeQL endpoints must NOT be probed when hyperspace already covers the repo")
	}
}
