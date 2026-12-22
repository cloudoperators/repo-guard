// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
	internalgithub "github.com/cloudoperators/repo-guard/internal/github"
)

const org = "smoke-org"

func fixtures() []internalgithub.MockRepo {
	return []internalgithub.MockRepo{
		{Name: "code-covered",
			Languages:            map[string]int{"Go": 10000},
			GHASStatus:           "enabled",
			SecretScanningStatus: "enabled",
			Files: map[string]string{
				"renovate.json5":               "{}",
				".github/workflows/codeql.yml": "name: codeql",
				".bot/config.json":             `{"review":{"enabled":true}}`,
			},
			CodeQLAnalyses: 1,
		},
		{Name: "code-bare", Languages: map[string]int{"Python": 5000}},
		{Name: "docs-only", Languages: map[string]int{"Markdown": 8000, "YAML": 2000}},
		{Name: "code-depupdater",
			Languages: map[string]int{"Java": 3000},
			Files:     map[string]string{".github/dependabot.yml": "version: 2"},
		},
		{Name: "code-broken", Languages: map[string]int{"Go": 1}, ProbeFailStatus: http.StatusInternalServerError},
	}
}

func mockClient(t *testing.T) *github.Client {
	t.Helper()
	srv := httptest.NewServer(internalgithub.NewMockGitHubMux(internalgithub.MockConfig{Org: org, Repos: fixtures()}))
	t.Cleanup(srv.Close)
	c, err := github.NewClient(github.WithHTTPClient(srv.Client()), github.WithEnterpriseURLs(srv.URL+"/api/v3/", srv.URL+"/"))
	require.NoError(t, err)
	return c
}

func selector(p v1.RepoPredicate) *v1.RepositorySelector {
	return &v1.RepositorySelector{Match: v1.RepoCondition{Predicate: &p}}
}

func TestScanIsCode(t *testing.T) {
	rep, err := scan(t.Context(), mockClient(t), org, selector(v1.RepoPredicateIsCode), facts.DefaultConfig())
	require.NoError(t, err)
	// code-broken cannot be classified and is fail-safe included.
	assert.Equal(t, []string{"code-bare", "code-broken", "code-covered", "code-depupdater"}, rep.Include)
	assert.Equal(t, 3, rep.Matched)
	assert.Equal(t, 1, rep.Undetermined)
	assert.Equal(t, 5, rep.Total)
}

func TestScanExclude(t *testing.T) {
	sel := selector(v1.RepoPredicateIsCode)
	sel.Exclude = []string{"code-bare", "code-broken"}
	rep, err := scan(t.Context(), mockClient(t), org, sel, facts.DefaultConfig())
	require.NoError(t, err)
	assert.Equal(t, []string{"code-covered", "code-depupdater"}, rep.Include)
	assert.Equal(t, 2, rep.Excluded)
	assert.Zero(t, rep.Undetermined, "excluded repos are not probed")
}

func TestScanCoveragePolicyWithCustomProbe(t *testing.T) {
	cfg, err := facts.ParseConfig([]byte(`
probes:
- name: review-bot
  path: .bot/config.json
  jsonPath: review.enabled
  equals: true
`))
	require.NoError(t, err)
	sel := &v1.RepositorySelector{
		Match: v1.RepoCondition{AllOf: []v1.RepoConditionL2{
			{Predicate: new(v1.RepoPredicateIsCode)},
			{Predicate: new(v1.RepoPredicateHasDepUpdater)},
			{AnyOf: []v1.RepoConditionL3{
				{Predicate: new(v1.RepoPredicateCodeQL)},
				{Predicate: new(v1.RepoPredicate("custom:review-bot"))},
			}},
		}},
		Exclude: []string{"code-broken"},
	}
	rep, err := scan(t.Context(), mockClient(t), org, sel, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"code-covered"}, rep.Include)
}

func TestRunRejectsUnconfiguredProbe(t *testing.T) {
	err := run([]string{"-org", org, "-predicate", "custom:missing", "-token", "x"}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}

func TestResolveSelector(t *testing.T) {
	_, _, err := resolveSelector(&options{org: "o"})
	require.Error(t, err, "inline mode needs -predicate")

	path := filepath.Join(t.TempDir(), "rs.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
apiVersion: repo-guard.cloudoperators.dev/v1
kind: GithubOrganizationRuleset
metadata: {name: rs}
spec:
  github: gh
  organization: acme
  name: rs
  enforcement: active
  repositorySelector:
    match:
      allOf:
      - predicate: is_code
      - not: {predicate: archived}
    exclude: [legacy]
`), 0o600))
	gotOrg, sel, err := resolveSelector(&options{rulesetYAML: path})
	require.NoError(t, err)
	assert.Equal(t, "acme", gotOrg)
	assert.Equal(t, []string{"legacy"}, sel.Exclude)
	require.Len(t, sel.Match.AllOf, 2)
}

func TestEmitTable(t *testing.T) {
	rep, err := scan(t.Context(), mockClient(t), org, selector(v1.RepoPredicateIsCode), facts.DefaultConfig())
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, emitTable(&buf, rep))
	assert.Contains(t, buf.String(), "UNDETERMINED")
	assert.Contains(t, buf.String(), "org=smoke-org total=5 matched=3 undetermined=1 excluded=0 included=4")
}
