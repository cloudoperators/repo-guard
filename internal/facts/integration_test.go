// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package facts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	gh "github.com/cloudoperators/repo-guard/internal/ghrest"
	gogithub "github.com/google/go-github/v93/github"
)

// TestGatherer_ThroughGoGithubClient is the highest-risk bridge test: it proves
// the ported ghrest client, when fed the *http.Client and base URL from a
// go-github Enterprise client (exactly how the controller builds it via
// cc.NewInstallationClient(...).Client() + .BaseURL()), (1) routes requests to
// the GHES "/api/v3/..." prefix and (2) does NOT double-authenticate — the
// go-github transport's single Authorization header survives and ghrest adds no
// second one (its Token is empty).
//
// This is the seam the whole integration rests on; a regression here (wrong base
// URL join, or ghrest minting its own header) would silently break fact
// gathering in production against GHES.
func TestGatherer_ThroughGoGithubClient(t *testing.T) {
	var (
		mu        sync.Mutex
		gotPaths  []string
		authSeen  []string // one entry per request: the Authorization header value
		authCount int      // requests carrying exactly one Authorization header
	)

	mux := http.NewServeMux()
	// Org repos listing — page 1 returns one repo, page 2 returns empty to stop paging.
	mux.HandleFunc("/api/v3/orgs/acme/repos", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`[{"name":"svc","archived":false,` +
				`"security_and_analysis":{"advanced_security":{"status":"enabled"},"secret_scanning":{"status":"enabled"}}}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	})
	// Languages probe for the one repo.
	mux.HandleFunc("/api/v3/repos/acme/svc/languages", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Go":1000}`))
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPaths = append(gotPaths, r.URL.Path)
		vals := r.Header.Values("Authorization")
		if len(vals) == 1 {
			authCount++
			authSeen = append(authSeen, vals[0])
		} else {
			authSeen = append(authSeen, strings.Join(vals, " | "))
		}
		mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	// Build a go-github Enterprise client exactly like the production path's
	// installation client: an auth token baked into the transport, and the GHES
	// "/api/v3/" base URL. This is what cc.NewInstallationClient(...) yields.
	ghc, err := gogithub.NewClient(
		gogithub.WithHTTPClient(srv.Client()),
		gogithub.WithAuthToken("installation-token"),
		gogithub.WithEnterpriseURLs(srv.URL+"/api/v3/", srv.URL+"/"),
	)
	if err != nil {
		t.Fatalf("new go-github client: %v", err)
	}

	// The controller's exact construction (githuborganizationruleset_selector.go):
	// feed go-github's *http.Client and base URL into ghrest with an EMPTY Token.
	factsClient := &gh.Client{
		HTTP:       ghc.Client(),
		BaseURL:    strings.TrimRight(ghc.BaseURL(), "/"),
		MaxRetries: 1,
	}
	gatherer := NewGatherer(factsClient, "acme")

	repos, err := gatherer.ListRepos(context.Background())
	if err != nil {
		t.Fatalf("ListRepos: %v", err)
	}
	if len(repos) != 1 || repos[0].Name != "svc" {
		t.Fatalf("ListRepos = %+v, want one repo named svc", repos)
	}

	// Drive a fact probe so the /repos/... path is exercised through the bridge too.
	f, err := gatherer.GatherFacts(context.Background(), repos[0])
	if err != nil {
		t.Fatalf("GatherFacts: %v", err)
	}
	if !f.IsCode {
		t.Errorf("IsCode = false, want true (Go repo)")
	}
	if !f.GHASEnabled || !f.SecretScanningOn {
		t.Errorf("security facts not read: GHAS=%v secretScanning=%v", f.GHASEnabled, f.SecretScanningOn)
	}

	mu.Lock()
	defer mu.Unlock()

	// (1) Every request must have hit the GHES /api/v3 prefix.
	if len(gotPaths) == 0 {
		t.Fatal("no requests reached the server")
	}
	for _, p := range gotPaths {
		if !strings.HasPrefix(p, "/api/v3/") {
			t.Errorf("request path %q is not under the GHES /api/v3 prefix", p)
		}
	}

	// (2) No double-auth: every request carried exactly one Authorization header,
	// and it was go-github's token (ghrest, with an empty Token, added none).
	if authCount != len(gotPaths) {
		t.Errorf("expected exactly one Authorization header per request; got %d single-auth of %d requests (%v)",
			authCount, len(gotPaths), authSeen)
	}
	for _, a := range authSeen {
		if a != "Bearer installation-token" && a != "token installation-token" {
			t.Errorf("unexpected Authorization value %q — ghrest must not mint its own header", a)
		}
	}
}
