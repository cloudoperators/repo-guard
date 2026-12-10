// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/ghrest"
	internalgithub "github.com/cloudoperators/repo-guard/internal/github"
)

// factsFixtures returns the facts-bearing repositories the selector engine
// classifies, mirroring the controller suite's selfix-* set so this smoke test
// and the operator assert against the same ground truth.
func factsFixtures() []internalgithub.MockRepo {
	return []internalgithub.MockRepo{
		{Name: "public-repo", Private: false},
		{Name: "private-repo", Private: true},
		{Name: "selfix-code-covered",
			Languages:            map[string]int{"Go": 10000},
			GHASStatus:           "enabled",
			SecretScanningStatus: "enabled",
			DepUpdaterFiles:      []string{"renovate.json5"},
			CodeQLWorkflowFile:   true,
			CodeQLAnalyses:       1,
		},
		{Name: "selfix-code-bare", Languages: map[string]int{"Python": 5000}},
		{Name: "selfix-docs-only", Languages: map[string]int{"Markdown": 8000, "YAML": 2000}},
		{Name: "selfix-code-depupdater",
			Languages:       map[string]int{"Java": 3000},
			DepUpdaterFiles: []string{".github/dependabot.yml"},
		},
	}
}

// mockClient stands up the shared GitHub mock with the facts fixtures and
// returns a ghrest.Client (token mode; the mock ignores auth) pointed at it.
func mockClient(t *testing.T, org string) *ghrest.Client {
	t.Helper()
	srv, _ := internalgithub.NewMockGitHubServer(t, internalgithub.MockConfig{
		Org:   org,
		Repos: factsFixtures(),
	})
	return &ghrest.Client{HTTP: http.DefaultClient, BaseURL: srv.URL + "/api/v3", Token: "mock", MaxRetries: 1}
}

func codePredicate() *v1.RepositorySelector {
	p := v1.RepoPredicate("is_code")
	return &v1.RepositorySelector{Match: v1.RepoCondition{Predicate: &p}}
}

func TestScanIsCodeIncludesOnlyCodeRepos(t *testing.T) {
	const org = "smoke-org"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rep, err := scan(ctx, mockClient(t, org), org, codePredicate())
	if err != nil {
		t.Fatalf("scan: %v", err)
	}

	want := map[string]bool{
		"selfix-code-bare":       true,
		"selfix-code-covered":    true,
		"selfix-code-depupdater": true,
	}
	if len(rep.Include) != len(want) {
		t.Fatalf("include = %v, want the 3 code repos", rep.Include)
	}
	for _, n := range rep.Include {
		if !want[n] {
			t.Errorf("unexpected repo in include list: %q", n)
		}
	}
	if rep.Undetermined != 0 {
		t.Errorf("undetermined = %d, want 0 (all fixtures classify cleanly)", rep.Undetermined)
	}
	if rep.Matched != 3 {
		t.Errorf("matched = %d, want 3", rep.Matched)
	}
}

func TestScanExcludeCarveOut(t *testing.T) {
	const org = "smoke-org"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sel := codePredicate()
	sel.Exclude = []string{"selfix-code-bare"}

	rep, err := scan(ctx, mockClient(t, org), org, sel)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, n := range rep.Include {
		if n == "selfix-code-bare" {
			t.Fatalf("excluded repo must never be included; got %v", rep.Include)
		}
	}
	if len(rep.Include) != 2 {
		t.Errorf("include = %v, want 2 code repos minus the carve-out", rep.Include)
	}
	if rep.Excluded != 1 {
		t.Errorf("excluded count = %d, want 1", rep.Excluded)
	}
}

func TestResolveSelectorInlineRequiresPredicate(t *testing.T) {
	_, err := resolveSelector(&options{org: "o"})
	if err == nil {
		t.Fatal("inline mode without -predicate should error")
	}
}
