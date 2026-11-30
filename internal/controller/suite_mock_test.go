// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"sync"

	internalgithub "github.com/cloudoperators/repo-guard/internal/github"
	. "github.com/onsi/ginkgo/v2"
)

// mockGitHubServer is the running mock server for the suite; non-nil in mock mode.
var mockGitHubServer *httptest.Server

// rulesetWriteCaptor records the repository include list the controller pushes on
// every ruleset POST/PUT, so the selector controller specs can assert the
// computed targets reached GitHub (the mock stores only name/enforcement
// otherwise). Keyed by ruleset id; guarded by its own mutex because the mock
// invokes the hook from the reconcile goroutine.
var rulesetWriteCaptor = struct {
	mu   sync.Mutex
	last map[int64][]string
}{last: map[int64][]string{}}

// recordRulesetWrite is the OnRulesetWrite hook installed on the mock config.
func recordRulesetWrite(id int64, include []string) {
	rulesetWriteCaptor.mu.Lock()
	defer rulesetWriteCaptor.mu.Unlock()
	cp := append([]string(nil), include...)
	rulesetWriteCaptor.last[id] = cp
}

// lastRulesetInclude returns the most recently pushed include list for a ruleset
// id and whether any write was captured for it.
func lastRulesetInclude(id int64) ([]string, bool) {
	rulesetWriteCaptor.mu.Lock()
	defer rulesetWriteCaptor.mu.Unlock()
	v, ok := rulesetWriteCaptor.last[id]
	return append([]string(nil), v...), ok
}

// isMockMode returns true when GITHUB_MOCK is "true" (the default for CI and
// local runs without real credentials).
func isMockMode() bool {
	v := os.Getenv("GITHUB_MOCK")
	return v == "" || v == "true"
}

// generateMockPrivateKey creates a throwaway RSA key at runtime for mock mode.
// go-githubapp needs a valid PKCS1 key to build JWT tokens; the mock server
// ignores the token, so the key never leaves the test process.
func generateMockPrivateKey() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic("suite_mock_test: failed to generate RSA key: " + err.Error())
	}
	block := &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}
	return string(pem.EncodeToMemory(block))
}

// startMockGitHubServer starts the mock GitHub HTTP server and overrides
// TEST_ENV values so that githubCom / githubComSecret fixtures point at the
// mock instead of the real GitHub API.
//
// Must be called after loadTestEnv() and before initSharedResources().
func startMockGitHubServer() {
	By("starting mock GitHub HTTP server")

	cfg := internalgithub.MockConfig{
		Org:            TEST_ENV["ORGANIZATION"],
		OnRulesetWrite: recordRulesetWrite,
		Members: []internalgithub.MockUser{
			{Login: TEST_ENV["USER_0_GITHUB_USERNAME"], ID: mustParseInt64("USER_0_GITHUB_USERID", 1)},
			{Login: TEST_ENV["USER_1_GITHUB_USERNAME"], ID: mustParseInt64("USER_1_GITHUB_USERID", 2)},
			{Login: TEST_ENV["USER_2_GITHUB_USERNAME"], ID: mustParseInt64("USER_2_GITHUB_USERID", 3)},
			{Login: TEST_ENV["LDAP_GROUP_PROVIDER_USER_GITHUB_USERNAME"], ID: mustParseInt64("LDAP_GROUP_PROVIDER_USER_GITHUB_USERID", 4)},
		},
		Owners: []internalgithub.MockUser{
			{Login: TEST_ENV["USER_0_GITHUB_USERNAME"], ID: mustParseInt64("USER_0_GITHUB_USERID", 1)},
		},
		Teams: []internalgithub.MockTeam{
			{ID: 1, Name: TEST_ENV["TEAM_1"], Slug: TEST_ENV["TEAM_1"]},
			{ID: 2, Name: TEST_ENV["TEAM_2"], Slug: TEST_ENV["TEAM_2"]},
			{ID: 3, Name: TEST_ENV["ORGANIZATION_OWNER_TEAM"], Slug: TEST_ENV["ORGANIZATION_OWNER_TEAM"]},
			{ID: 4, Name: TEST_ENV["LDAP_GROUP_PROVIDER_TEAM_NAME"], Slug: TEST_ENV["LDAP_GROUP_PROVIDER_TEAM_NAME"]},
			{ID: 5, Name: TEST_ENV["EMP_HTTP_TEAM_NAME"], Slug: TEST_ENV["EMP_HTTP_TEAM_NAME"]},
			{ID: 6, Name: TEST_ENV["EMP_STATIC_TEAM_NAME"], Slug: TEST_ENV["EMP_STATIC_TEAM_NAME"]},
			// Teams used by the repository-assignment test (githuborganization_repository_test.go)
			{ID: 7, Name: TEST_DEFAULT_PUBLIC_REPO_PULL, Slug: TEST_DEFAULT_PUBLIC_REPO_PULL},
			{ID: 8, Name: TEST_DEFAULT_PUBLIC_REPO_PUSH, Slug: TEST_DEFAULT_PUBLIC_REPO_PUSH},
			{ID: 9, Name: TEST_DEFAULT_PUBLIC_REPO_ADMIN, Slug: TEST_DEFAULT_PUBLIC_REPO_ADMIN},
			{ID: 10, Name: TEST_DEFAULT_PRIVATE_REPO_PULL, Slug: TEST_DEFAULT_PRIVATE_REPO_PULL},
			{ID: 11, Name: TEST_DEFAULT_PRIVATE_REPO_PUSH, Slug: TEST_DEFAULT_PRIVATE_REPO_PUSH},
			{ID: 12, Name: TEST_DEFAULT_PRIVATE_REPO_ADMIN, Slug: TEST_DEFAULT_PRIVATE_REPO_ADMIN},
			{ID: 13, Name: TEST_CUSTOM_TEAM, Slug: TEST_CUSTOM_TEAM},
			{ID: 14, Name: TEST_DEFAULT_INTERNAL_REPO_PULL, Slug: TEST_DEFAULT_INTERNAL_REPO_PULL},
			{ID: 15, Name: TEST_DEFAULT_INTERNAL_REPO_PUSH, Slug: TEST_DEFAULT_INTERNAL_REPO_PUSH},
			{ID: 16, Name: TEST_DEFAULT_INTERNAL_REPO_ADMIN, Slug: TEST_DEFAULT_INTERNAL_REPO_ADMIN},
			// Enterprise-managed team — should be silently filtered by List() and
			// never trigger remove operations.
			{ID: 17, Name: TEST_ENTERPRISE_TEAM, Slug: TEST_ENTERPRISE_TEAM, Type: "enterprise"},
		},
		Repos: []internalgithub.MockRepo{
			{Name: "public-repo", Private: false},
			{Name: "private-repo", Private: true},
			// Archived repo — should be silently filtered by List() and never
			// trigger repository-team operations.
			{Name: TEST_ARCHIVED_REPO, Private: false, Archived: true},
			// Locked repo — GitHub returns 422 "This repository is locked and cannot
			// be modified." for team-add; the controller must skip, not fail.
			{Name: TEST_LOCKED_REPO, Private: false, Locked: true},

			// --- repository-selector fixtures (facts-bearing) ---
			// Consumed only by the selector controller specs via the fact gatherer.
			// Prefixed "selfix-" so they never collide with the repo/team specs,
			// which address repos by their own distinct names. Each carries the
			// facts its name implies so an is_code / coverage selector has a
			// deterministic expected include set.
			{
				Name:                 "selfix-code-covered",
				Languages:            map[string]int{"Go": 10000},
				GHASStatus:           "enabled",
				SecretScanningStatus: "enabled",
				DepUpdaterFiles:      []string{"renovate.json5"},
				CodeQLWorkflowFile:   true,
				CodeQLAnalyses:       1,
			},
			{
				Name:      "selfix-code-bare",
				Languages: map[string]int{"Python": 5000},
			},
			{
				Name:      "selfix-docs-only",
				Languages: map[string]int{"Markdown": 8000, "YAML": 2000},
			},
			{
				Name:            "selfix-code-depupdater",
				Languages:       map[string]int{"Java": 3000},
				DepUpdaterFiles: []string{".github/dependabot.yml"},
			},
			// selfix-probe-fail lists and classifies at the org level, but its
			// per-repo fact probes (languages / code-scanning / contents) return
			// 500, driving the gatherer's "undetermined" path. An undetermined repo
			// is fail-safe-included regardless of the selector, so it appears in
			// every selector's include set and bumps UndeterminedRepositoryCount.
			{
				Name:            "selfix-probe-fail",
				Languages:       map[string]int{"Go": 9000},
				ProbeFailStatus: 500,
			},
			// selfix-drop-1..6 match has_dep_updater but NOT is_code (no language,
			// just a dep-updater file). They exist only to give the drop-ratchet
			// spec a large current include set that a narrower selector then
			// shrinks past the 20% threshold. They are invisible to the is_code
			// specs above (is_code=false, determined → excluded).
			{Name: "selfix-drop-1", DepUpdaterFiles: []string{".github/dependabot.yml"}},
			{Name: "selfix-drop-2", DepUpdaterFiles: []string{".github/dependabot.yml"}},
			{Name: "selfix-drop-3", DepUpdaterFiles: []string{".github/dependabot.yml"}},
			{Name: "selfix-drop-4", DepUpdaterFiles: []string{".github/dependabot.yml"}},
			{Name: "selfix-drop-5", DepUpdaterFiles: []string{".github/dependabot.yml"}},
			{Name: "selfix-drop-6", DepUpdaterFiles: []string{".github/dependabot.yml"}},
		},
	}

	mockGitHubServer, _ = internalgithub.NewMockGitHubServer(GinkgoT(), cfg)

	// Override V3 API URL so the GithubReconciler points go-githubapp at the mock.
	TEST_ENV["GITHUB_V3_API_URL"] = mockGitHubServer.URL + "/api/v3/"
	// Override V4 (GraphQL) API URL so ExtendedListGraphQL hits the mock server.
	TEST_ENV["GITHUB_V4_API_URL"] = mockGitHubServer.URL + "/api/graphql"
	// Generate a throwaway private key so go-githubapp can build valid JWTs.
	// The mock server accepts requests without validating the JWT signature.
	TEST_ENV["GITHUB_PRIVATE_KEY"] = generateMockPrivateKey()
	// Provide dummy values for fields required by the secret spec.
	if TEST_ENV["GITHUB_CLIENT_ID"] == "" {
		TEST_ENV["GITHUB_CLIENT_ID"] = "mock-client-id"
	}
	if TEST_ENV["GITHUB_CLIENT_SECRET"] == "" {
		TEST_ENV["GITHUB_CLIENT_SECRET"] = "mock-client-secret"
	}
	// Any non-zero integration ID is fine; JWTs are sent to the mock and ignored.
	if TEST_ENV["GITHUB_INTEGRATION_ID"] == "" {
		TEST_ENV["GITHUB_INTEGRATION_ID"] = "1"
	}
}
