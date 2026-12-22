// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"

	"github.com/cloudoperators/repo-guard/internal/facts"
	internalgithub "github.com/cloudoperators/repo-guard/internal/github"
)

// The repository fact scanner is tested against its OWN mock GitHub server,
// reached through its own read-only "scanner" Github CR, in both mock and
// real-GitHub suite modes. Counting the requests that reach this server is how
// the specs prove the scanner makes no GitHub calls without a selector ruleset.
const (
	scanMainGithub    = "scan-main"    // what rulesets reference in spec.github
	scanScannerGithub = "scan-scanner" // the read-only scanner Github CR
	scanOrg           = "scan-org"
	scanProbeName     = "codeowners"
)

var (
	scannerMockServer    *httptest.Server
	scannerMockRateLimit = &internalgithub.MockRateLimit{}
	scannerMockRequests  atomic.Int64
)

// scannerMockRepos are the repositories of scanOrg with known facts.
func scannerMockRepos() []internalgithub.MockRepo {
	return []internalgithub.MockRepo{
		{ID: 501, Name: "svc-covered",
			Languages:            map[string]int{"Go": 1000},
			GHASStatus:           "enabled",
			SecretScanningStatus: "enabled",
			Files: map[string]string{
				".github/dependabot.yml":       "version: 2",
				".github/workflows/codeql.yml": "name: codeql",
				".github/CODEOWNERS":           "* @scan-org/team",
			},
			CodeQLAnalyses: 1,
		},
		{ID: 502, Name: "docs-only", Languages: map[string]int{"Markdown": 100}},
		// Needs sanitizing: uppercase, '_' and '.' are not valid in CR names.
		{ID: 503, Name: "My_Service.v2", Languages: map[string]int{"Python": 10}, Archived: true},
		{ID: 504, Name: "flaky", Languages: map[string]int{"Go": 1}, ProbeFailStatus: http.StatusInternalServerError},
		{ID: 505, Name: "infra", Languages: map[string]int{"HCL": 10}, Files: map[string]string{"renovate.json": "{}"}},
	}
}

// startScannerMockServer starts the scanner's mock GitHub, counting every request.
func startScannerMockServer() {
	By("starting the repository scanner's mock GitHub server")
	mux := internalgithub.NewMockGitHubMux(internalgithub.MockConfig{
		Org:            scanOrg,
		Repos:          scannerMockRepos(),
		InstallationID: 77,
		RateLimit:      scannerMockRateLimit,
	})
	scannerMockServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scannerMockRequests.Add(1)
		mux.ServeHTTP(w, r)
	}))
	DeferCleanup(scannerMockServer.Close)
}

// scannerTestOptions configures the scanner for the suite: small chunks and a
// short interval so passes complete and repeat within the spec timeouts.
func scannerTestOptions() RepoScannerOptions {
	cfg := facts.DefaultConfig()
	cfg.Probes = []facts.Probe{{Name: scanProbeName, Path: ".github/CODEOWNERS"}}
	return RepoScannerOptions{
		ScannerGithubs: map[string]string{scanMainGithub: scanScannerGithub},
		ChunkSize:      2,
		Interval:       4 * time.Second,
		ChunkDelay:     100 * time.Millisecond,
		Facts:          cfg,
	}
}
