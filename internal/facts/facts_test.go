// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package facts

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalgithub "github.com/cloudoperators/repo-guard/internal/github"
)

const testOrg = "facts-org"

// newClient returns a go-github client for an httptest server serving h.
func newClient(t *testing.T, h http.Handler) *github.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := github.NewClient(
		github.WithHTTPClient(srv.Client()),
		github.WithAuthToken("test-token"),
		github.WithEnterpriseURLs(srv.URL+"/api/v3/", srv.URL+"/"),
	)
	require.NoError(t, err)
	return c
}

// recorder counts requests by path so tests can assert which probes ran.
type recorder struct {
	mu    sync.Mutex
	paths []string
	next  http.Handler
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.mu.Unlock()
	r.next.ServeHTTP(w, req)
}

func (r *recorder) calls(substr string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.paths {
		if strings.Contains(p, substr) {
			n++
		}
	}
	return n
}

// mockGatherer serves repos from the shared GitHub mock.
func mockGatherer(t *testing.T, cfg Config, repos ...internalgithub.MockRepo) (*Gatherer, *recorder) {
	t.Helper()
	rec := &recorder{next: internalgithub.NewMockGitHubMux(internalgithub.MockConfig{Org: testOrg, Repos: repos})}
	return NewGatherer(newClient(t, rec), testOrg, cfg), rec
}

// gatherOne lists the org and gathers facts for the named repo.
func gatherOne(t *testing.T, g *Gatherer, name string, need Need) (RepoFacts, error) {
	t.Helper()
	repos, err := g.ListRepos(t.Context())
	require.NoError(t, err)
	for _, r := range repos {
		if r.GetName() == name {
			return g.GatherFacts(t.Context(), r, need)
		}
	}
	t.Fatalf("repo %q not listed", name)
	return RepoFacts{}, nil
}

func rawJSON(s string) json.RawMessage { return json.RawMessage(s) }

func TestIsCode(t *testing.T) {
	g := NewGatherer(nil, testOrg, DefaultConfig())
	cases := []struct {
		name  string
		langs map[string]int
		want  bool
	}{
		{"empty", map[string]int{}, false},
		{"docs only", map[string]int{"Markdown": 5000, "YAML": 200}, false},
		{"iac only", map[string]int{"HCL": 9000, "Dockerfile": 100}, false},
		{"deployment glue", map[string]int{"Shell": 900, "Smarty": 100, "Makefile": 50}, false},
		{"go repo", map[string]int{"Go": 40000, "Makefile": 300}, true},
		{"mixed with code", map[string]int{"Markdown": 100000, "Python": 50}, true},
		{"zero-byte code ignored", map[string]int{"Go": 0, "YAML": 500}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.isCode(tc.langs))
		})
	}
}

func TestIsCodeHonoursConfiguredLanguages(t *testing.T) {
	g := NewGatherer(nil, testOrg, Config{NonCodeLanguages: []string{"Go"}})
	assert.False(t, g.isCode(map[string]int{"Go": 100}))
	assert.True(t, g.isCode(map[string]int{"Markdown": 100}), "Markdown is code once it is not listed")

	all := NewGatherer(nil, testOrg, Config{})
	assert.True(t, all.isCode(map[string]int{"YAML": 1}), "an empty list makes every language code")
}

func TestParseConfig(t *testing.T) {
	t.Run("empty document keeps defaults", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(""))
		require.NoError(t, err)
		assert.Equal(t, DefaultConfig(), cfg)
	})

	t.Run("probes only keeps default languages", func(t *testing.T) {
		cfg, err := ParseConfig([]byte(`
probes:
- name: codeowners
  path: .github/CODEOWNERS
- name: review-bot
  path: .bot/config.json
  jsonPath: features.review.enabled
  equals: true
`))
		require.NoError(t, err)
		assert.Equal(t, defaultNonCodeLanguages, cfg.NonCodeLanguages)
		require.Len(t, cfg.Probes, 2)
		p, ok := cfg.Probe("review-bot")
		require.True(t, ok)
		assert.Equal(t, "features.review.enabled", p.JSONPath)
		assert.JSONEq(t, "true", string(p.Equals))
	})

	t.Run("equals null is a value, not an omission", func(t *testing.T) {
		for _, doc := range []string{
			"probes: [{name: a, path: x.json, jsonPath: b, equals: null}]",
			"probes: [{name: a, path: x.json, jsonPath: b, equals: ~}]",
		} {
			cfg, err := ParseConfig([]byte(doc))
			require.NoError(t, err, doc)
			p, ok := cfg.Probe("a")
			require.True(t, ok)
			assert.JSONEq(t, "null", string(p.Equals))
		}
	})

	t.Run("explicit language list replaces defaults", func(t *testing.T) {
		cfg, err := ParseConfig([]byte("nonCodeLanguages: [Markdown]\n"))
		require.NoError(t, err)
		assert.Equal(t, []string{"Markdown"}, cfg.NonCodeLanguages)

		cfg, err = ParseConfig([]byte("nonCodeLanguages: []\n"))
		require.NoError(t, err)
		assert.Empty(t, cfg.NonCodeLanguages)
	})

	t.Run("unknown fields are rejected", func(t *testing.T) {
		_, err := ParseConfig([]byte("nonCodeLanguage: [Markdown]\n"))
		require.Error(t, err)
	})

	t.Run("invalid probes are rejected", func(t *testing.T) {
		cases := map[string]string{
			"bad name":        "probes: [{name: Bad_Name, path: a}]",
			"duplicate name":  "probes: [{name: a, path: x}, {name: a, path: y}]",
			"missing path":    "probes: [{name: a}]",
			"jsonPath alone":  "probes: [{name: a, path: x, jsonPath: b}]",
			"equals alone":    "probes: [{name: a, path: x, equals: 1}]",
			"empty segment":   "probes: [{name: a, path: x, jsonPath: 'b..c', equals: 1}]",
			"name too long":   fmt.Sprintf("probes: [{name: %s, path: x}]", strings.Repeat("a", 64)),
			"trailing hyphen": "probes: [{name: a-, path: x}]",
		}
		for name, doc := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := ParseConfig([]byte(doc))
				require.Error(t, err)
			})
		}
	})
}

func TestJSONPathEquals(t *testing.T) {
	doc := []byte(`{"nothing":null,"features":{"review":{"enabled":true,"level":2,"mode":"strict"}},"list":[{"x":"a"},{"x":"b"}]}`)
	cases := []struct {
		path, want string
		match      bool
	}{
		{"features.review.enabled", `true`, true},
		{"features.review.enabled", `false`, false},
		{"features.review.level", `2`, true},
		{"features.review.level", `2.0`, true},
		{"features.review.level", `"2"`, false},
		{"features.review.mode", `"strict"`, true},
		{"features.review", `{"mode":"strict","level":2,"enabled":true}`, true},
		{"list.1.x", `"b"`, true},
		{"nothing", `null`, true},
		{"nothing", `false`, false},
		{"list.2.x", `"b"`, false},
		{"list.-1.x", `"b"`, false},
		{"list.x", `"b"`, false},
		{"features.missing", `true`, false},
		{"features.missing", `null`, false},
		{"features.review.enabled.deeper", `true`, false},
	}
	for _, tc := range cases {
		t.Run(tc.path+"="+tc.want, func(t *testing.T) {
			assert.Equal(t, tc.match, jsonPathEquals(doc, tc.path, json.RawMessage(tc.want)))
		})
	}
	assert.False(t, jsonPathEquals([]byte("not json"), "a", json.RawMessage(`1`)), "malformed JSON is false")
}

func TestIsCodeQLWorkflowName(t *testing.T) {
	for name, want := range map[string]bool{
		"codeql.yml": true, "codeql-analysis.yaml": true, "CodeQL.yml": true, "my-CODEQL-scan.yaml": true,
		"ci.yml": false, "security.yml": false, "": false,
	} {
		assert.Equal(t, want, isCodeQLWorkflowName(name), name)
	}
}

func TestGatherFactsBuiltins(t *testing.T) {
	g, _ := mockGatherer(t, DefaultConfig(),
		internalgithub.MockRepo{
			Name:                 "covered",
			Languages:            map[string]int{"Go": 1000},
			GHASStatus:           "enabled",
			SecretScanningStatus: "enabled",
			Files: map[string]string{
				".github/renovate.json5":       "{}",
				".github/workflows/codeql.yml": "name: codeql",
				".github/workflows/ci.yml":     "name: ci",
			},
			CodeQLAnalyses: 1,
		},
		internalgithub.MockRepo{Name: "docs", Archived: true, Languages: map[string]int{"Markdown": 10}},
		internalgithub.MockRepo{Name: "default-setup", Languages: map[string]int{"Java": 1}, CodeQLDefaultSetupState: "configured"},
		internalgithub.MockRepo{
			Name: "codeql-never-ran",
			// The workflow file exists but no analysis was ever recorded.
			Files: map[string]string{".github/workflows/codeql.yml": "name: codeql"},
		},
		internalgithub.MockRepo{
			Name: "codeql-never-ran-other-tool",
			// A never-run CodeQL workflow plus a Semgrep SARIF upload is not CodeQL coverage.
			Files:         map[string]string{".github/workflows/codeql.yml": "name: codeql"},
			OtherAnalyses: 3,
		},
		internalgithub.MockRepo{
			Name: "codeql-dir-not-file",
			// A directory named like a workflow is not a workflow.
			Files:          map[string]string{".github/workflows/codeql/readme.md": "x"},
			CodeQLAnalyses: 1,
		},
	)

	f, err := gatherOne(t, g, "covered", NeedAll(DefaultConfig()))
	require.NoError(t, err)
	assert.Equal(t, RepoFacts{Name: "covered", IsCode: true, HasDepUpdater: true, SecretScanningOn: true, GHASEnabled: true, CodeQLEnabled: true}, f)

	f, err = gatherOne(t, g, "docs", NeedAll(DefaultConfig()))
	require.NoError(t, err)
	assert.Equal(t, RepoFacts{Name: "docs", Archived: true}, f)

	f, err = gatherOne(t, g, "default-setup", Need{CodeQL: true})
	require.NoError(t, err)
	assert.True(t, f.CodeQLEnabled)

	f, err = gatherOne(t, g, "codeql-never-ran", Need{CodeQL: true})
	require.NoError(t, err)
	assert.False(t, f.CodeQLEnabled)

	f, err = gatherOne(t, g, "codeql-never-ran-other-tool", Need{CodeQL: true})
	require.NoError(t, err)
	assert.False(t, f.CodeQLEnabled)

	f, err = gatherOne(t, g, "codeql-dir-not-file", Need{CodeQL: true})
	require.NoError(t, err)
	assert.False(t, f.CodeQLEnabled)
}

func TestGatherFactsOnlyCallsWhatIsNeeded(t *testing.T) {
	g, rec := mockGatherer(t, DefaultConfig(), internalgithub.MockRepo{Name: "r", OmitSecurityAnalysis: true})

	f, err := gatherOne(t, g, "r", Need{})
	require.NoError(t, err, "an absent security_and_analysis block only matters when it is needed")
	assert.Equal(t, RepoFacts{Name: "r"}, f)
	assert.Zero(t, rec.calls("/repos/"), "no per-repo calls for an empty Need")

	_, err = gatherOne(t, g, "r", Need{IsCode: true})
	require.NoError(t, err)
	assert.Equal(t, 1, rec.calls("/languages"))
	assert.Zero(t, rec.calls("/contents/"))
	assert.Zero(t, rec.calls("/code-scanning/"))
}

func TestGatherFactsAbsentSecurityAndAnalysisIsUndetermined(t *testing.T) {
	g, _ := mockGatherer(t, DefaultConfig(), internalgithub.MockRepo{Name: "r", OmitSecurityAnalysis: true})
	_, err := gatherOne(t, g, "r", Need{SecurityAndAnalysis: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "security_and_analysis is absent")
}

// TestErrorContract checks that only a 404 reads as "absent"; every other
// status makes the repository undetermined, for every probe kind.
func TestErrorContract(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Probes = []Probe{{Name: "exists", Path: "x"}}
	needs := map[string]Need{
		"is_code":         {IsCode: true},
		"has_dep_updater": {DepUpdater: true},
		"codeql":          {CodeQL: true},
		"custom":          {Custom: []string{"exists"}},
	}
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError, http.StatusBadGateway} {
		g, _ := mockGatherer(t, cfg, internalgithub.MockRepo{Name: "r", ProbeFailStatus: status})
		for name, need := range needs {
			t.Run(fmt.Sprintf("%s/%d", name, status), func(t *testing.T) {
				_, err := gatherOne(t, g, "r", need)
				require.Error(t, err)
				assert.False(t, IsNotFound(err))
			})
		}
	}

	t.Run("404 is a definite false", func(t *testing.T) {
		g, _ := mockGatherer(t, cfg, internalgithub.MockRepo{Name: "r"})
		f, err := gatherOne(t, g, "r", Need{DepUpdater: true, CodeQL: true, Custom: []string{"exists"}})
		require.NoError(t, err)
		assert.Equal(t, RepoFacts{Name: "r", Custom: map[string]bool{"exists": false}}, f)
	})
}

func TestCustomProbes(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Probes = []Probe{
		{Name: "codeowners", Path: ".github/CODEOWNERS"},
		{Name: "review-bot", Path: ".bot/config.json", JSONPath: "features.review.enabled", Equals: rawJSON("true")},
	}
	g, _ := mockGatherer(t, cfg,
		internalgithub.MockRepo{Name: "on", Files: map[string]string{
			".github/CODEOWNERS": "* @org/team",
			".bot/config.json":   `{"features":{"review":{"enabled":true}}}`,
		}},
		internalgithub.MockRepo{Name: "off", Files: map[string]string{".bot/config.json": `{"features":{"review":{"enabled":false}}}`}},
		internalgithub.MockRepo{Name: "malformed", Files: map[string]string{".bot/config.json": `{not json`}},
		internalgithub.MockRepo{Name: "dir", Files: map[string]string{".github/CODEOWNERS/nested": "x"}},
		internalgithub.MockRepo{Name: "absent"},
	)
	need := NeedAll(cfg)
	need = Need{Custom: need.Custom}

	cases := map[string]map[string]bool{
		"on":        {"codeowners": true, "review-bot": true},
		"off":       {"codeowners": false, "review-bot": false},
		"malformed": {"codeowners": false, "review-bot": false},
		"dir":       {"codeowners": false, "review-bot": false},
		"absent":    {"codeowners": false, "review-bot": false},
	}
	for repo, want := range cases {
		t.Run(repo, func(t *testing.T) {
			f, err := gatherOne(t, g, repo, need)
			require.NoError(t, err)
			assert.Equal(t, want, f.Custom)
		})
	}

	t.Run("unconfigured probe is an error", func(t *testing.T) {
		_, err := gatherOne(t, g, "on", Need{Custom: []string{"nope"}})
		require.Error(t, err)
	})
}

// TestCustomProbeTooLargeIsUndetermined covers files the Contents API cannot
// deliver inline (> 1 MB, encoding "none"): unreadable is not "absent".
func TestCustomProbeTooLargeIsUndetermined(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/repos/"+testOrg+"/big/contents/cfg.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"file","name":"cfg.json","encoding":"none","content":""}`))
	})
	cfg := Config{Probes: []Probe{{Name: "p", Path: "cfg.json", JSONPath: "a", Equals: rawJSON("1")}}}
	g := NewGatherer(newClient(t, mux), testOrg, cfg)
	_, err := g.GatherFacts(t.Context(), &github.Repository{Name: new("big")}, Need{Custom: []string{"p"}})
	require.Error(t, err)
}

func TestListReposPaginates(t *testing.T) {
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/orgs/"+testOrg+"/repos", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"name":"c"}]`))
			return
		}
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		w.Header().Set("Link", fmt.Sprintf(`<%s/api/v3/orgs/%s/repos?per_page=100&page=2>; rel="next"`, srvURL, testOrg))
		_, _ = w.Write([]byte(`[{"name":"a"},{"name":"b"}]`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	srvURL = srv.URL
	c, err := github.NewClient(github.WithHTTPClient(srv.Client()), github.WithEnterpriseURLs(srv.URL+"/api/v3/", srv.URL+"/"))
	require.NoError(t, err)

	repos, err := NewGatherer(c, testOrg, DefaultConfig()).ListRepos(t.Context())
	require.NoError(t, err)
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		names = append(names, r.GetName())
	}
	assert.Equal(t, []string{"a", "b", "c"}, names)
}
