// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// Verified against github.com/google/go-github/v93

package github

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"

	"github.com/gosimple/slug"
)

// MockConfig defines the canned data served by the mock GitHub HTTP server.
type MockConfig struct {
	Org      string
	Members  []MockUser // all org members (role=all)
	Owners   []MockUser // org owners (role=admin)
	Teams    []MockTeam
	Repos    []MockRepo
	Rulesets []MockRuleset
	// OnRulesetWrite, when set, is called with the ruleset id and the decoded
	// repository_name.include list on every POST/PUT to the rulesets API. It lets
	// a test observe the include list the controller computed and pushed (the mock
	// otherwise stores only name/enforcement). Called under the server's state
	// lock; keep it fast and non-blocking.
	OnRulesetWrite func(id int64, include []string)
}

// rulesetWriteBody is the subset of a ruleset create/update payload the mock
// decodes to surface the pushed repository include list to OnRulesetWrite.
type rulesetWriteBody struct {
	Name        string `json:"name"`
	Enforcement string `json:"enforcement"`
	Conditions  *struct {
		RepositoryName *struct {
			Include []string `json:"include"`
		} `json:"repository_name"`
	} `json:"conditions"`
}

// include extracts the repository_name.include list, or nil when absent.
func (b rulesetWriteBody) include() []string {
	if b.Conditions == nil || b.Conditions.RepositoryName == nil {
		return nil
	}
	return b.Conditions.RepositoryName.Include
}

// MockUser represents a GitHub user for mock purposes.
type MockUser struct {
	Login string
	ID    int64
}

// MockTeam represents a GitHub team for mock purposes.
type MockTeam struct {
	ID   int64
	Name string
	Slug string
	Type string // "organization" (default) or "enterprise"
}

// teamType returns the effective team type, defaulting to "organization".
func (t MockTeam) teamType() string {
	if t.Type != "" {
		return t.Type
	}
	return "organization"
}

// MockRepo represents a GitHub repository for mock purposes.
type MockRepo struct {
	Name       string
	Private    bool
	Visibility string // "public", "private", or "internal"; defaults derived from Private when empty
	Archived   bool
	Disabled   bool
	Locked     bool // if true, PUT team-repo returns 422 "This repository is locked and cannot be modified."
	Teams      []MockTeamWithPermission

	// --- repository-selector fact probes (see internal/facts) ---
	// Languages is the GitHub linguist map (language -> bytes) served at the
	// repo's languages_url. nil/empty => the isCode probe sees no code.
	Languages map[string]int
	// GHASStatus / SecretScanningStatus populate the security_and_analysis block
	// in the org-repos listing. "enabled" means on; any other value (incl. "")
	// means off. When BOTH are empty the block is still emitted (status "disabled")
	// so the gatherer's hard-fail on an ABSENT block is not tripped; set
	// OmitSecurityAnalysis to simulate a GHES that drops the block entirely.
	GHASStatus           string
	SecretScanningStatus string
	// OmitSecurityAnalysis, when true, omits the security_and_analysis block from
	// the listing for this repo — reproducing the GHES behaviour the gatherer
	// hard-fails on.
	OmitSecurityAnalysis bool
	// DepUpdaterFiles are repo-relative Contents paths that exist as files (e.g.
	// ".github/dependabot.yml", "renovate.json5"). Any path NOT in this set 404s.
	DepUpdaterFiles []string
	// HyperspaceReview, when true, serves a .hyperspace/pull_request_bot.json whose
	// features.review.auto_generate_review is true. When false the file 404s.
	HyperspaceReview bool
	// CodeQLDefaultSetupState is the code-scanning/default-setup state. ""/"not-configured"
	// fall through to the advanced-setup (workflow-file) probe; any other value
	// (e.g. "configured") is a definite CodeQL yes.
	CodeQLDefaultSetupState string
	// CodeQLWorkflowFile, when true, puts a codeql.yml in .github/workflows so the
	// advanced-setup probe finds it (then the analyses count decides liveness).
	CodeQLWorkflowFile bool
	// CodeQLAnalyses is the number of code-scanning analyses on record; >0 proves
	// an advanced-setup CodeQL workflow actually ran.
	CodeQLAnalyses int
	// ProbeFailStatus, when non-zero, makes this repo's fact probes (languages,
	// code-scanning, contents) return that HTTP status instead of real data. Use a
	// 5xx to drive the gatherer's per-repo "undetermined" path (fail-safe include)
	// in controller tests; the repo still lists and classifies at the org level.
	ProbeFailStatus int
}

// MockTeamWithPermission pairs a team slug with a permission for a repo.
type MockTeamWithPermission struct {
	Slug       string
	ID         int64
	Permission string
}

// MockRuleset represents a GitHub organization ruleset for mock purposes.
type MockRuleset struct {
	ID      int64
	Name    string
	Include []string // repository_name.include condition; returned by GET so drift/drop-ratchet logic sees live state
}

// rulesetToMap renders a MockRuleset as the GitHub ruleset JSON shape that
// go-github's GetRepositoryRuleset decodes, including the live
// conditions.repository_name.include list. The controller's currentIncludes
// reads that list back via provider.Get, so persisting and returning it here is
// what lets the drift / drop-ratchet guards observe live GitHub state in tests.
func rulesetToMap(rs MockRuleset, org string) map[string]any {
	include := rs.Include
	if include == nil {
		include = []string{}
	}
	return map[string]any{
		"id":          rs.ID,
		"name":        rs.Name,
		"source_type": "Organization",
		"source":      org,
		"target":      "branch",
		"enforcement": "active",
		"conditions": map[string]any{
			"repository_name": map[string]any{
				"include":   include,
				"exclude":   []string{},
				"protected": false,
			},
		},
	}
}

// MockTestHelper is a minimal interface satisfied by both *testing.T and
// Ginkgo's GinkgoT(), allowing NewMockGitHubServer to be called from either
// standard Go tests or Ginkgo test suites.
type MockTestHelper interface {
	Cleanup(func())
}

// NewMockGitHubServer starts an httptest.Server wired with canned GitHub API
// responses derived from cfg.  It returns the server and its mux so individual
// tests can register additional more-specific patterns (note: http.ServeMux
// panics on duplicate pattern registration, so existing handlers cannot be
// replaced — only extended with more-specific paths).
//
// To redirect go-github requests at this server, construct the client with
// WithEnterpriseURLs(srv.URL+"/api/v3/", srv.URL+"/").
func NewMockGitHubServer(t MockTestHelper, cfg MockConfig) (*httptest.Server, *http.ServeMux) {
	mux := http.NewServeMux()
	registerMockHandlers(mux, cfg)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, mux
}

// NewMockGitHubMux returns an *http.ServeMux pre-wired with canned GitHub API
// responses for cfg.  Use this when you want to attach the handlers to your own
// net/http server (e.g. a standalone long-running process) rather than an
// httptest.Server.
func NewMockGitHubMux(cfg MockConfig) *http.ServeMux {
	mux := http.NewServeMux()
	registerMockHandlers(mux, cfg)
	return mux
}

// registerMockHandlers wires all default GitHub API handlers onto mux.
func registerMockHandlers(mux *http.ServeMux, cfg MockConfig) {
	org := cfg.Org

	// stateMu guards all mutable mock state: teams, teamMembers, repos,
	// teamRepoPerms, orgAdmins, and orgMembers.
	var stateMu sync.Mutex

	// teams is a mutable copy of cfg.Teams so that POST /teams can add entries.
	teams := make([]MockTeam, len(cfg.Teams))
	copy(teams, cfg.Teams)

	// nextTeamID is the auto-increment counter for dynamically created teams.
	// Start at max seeded ID + 1 to avoid collisions with seeded teams.
	nextTeamID := int64(1)
	for _, t := range cfg.Teams {
		if t.ID >= nextTeamID {
			nextTeamID = t.ID + 1
		}
	}

	// teamMembers tracks the members of each team by slug.
	teamMembers := make(map[string][]MockUser)

	// teamRepoPerms tracks team-repo permission assignments: repoName -> []MockTeamWithPermission.
	// Seeded from cfg.Repos[*].Teams; updated by PUT/DELETE on the team repos endpoint.
	teamRepoPerms := make(map[string][]MockTeamWithPermission)
	for _, repo := range cfg.Repos {
		if len(repo.Teams) > 0 {
			perms := make([]MockTeamWithPermission, len(repo.Teams))
			copy(perms, repo.Teams)
			teamRepoPerms[repo.Name] = perms
		}
	}

	// repos is a mutable copy of cfg.Repos so that POST /repos can add entries.
	repos := make([]MockRepo, len(cfg.Repos))
	copy(repos, cfg.Repos)

	// lookupRepo finds a repo by name in the mutable repos slice (must be called with stateMu held).
	lookupRepo := func(name string) *MockRepo {
		for i := range repos {
			if repos[i].Name == name {
				return &repos[i]
			}
		}
		return nil
	}

	// teamExists reports whether a team with the given slug is present in the
	// mutable teams slice (must be called with stateMu held).
	teamExists := func(slug string) bool {
		for _, t := range teams {
			if t.Slug == slug {
				return true
			}
		}
		return false
	}

	// orgAdmins is the mutable set of org admins (login -> MockUser).
	// Seeded from cfg.Owners; updated when PUT /memberships/{user} sets role=admin.
	orgAdmins := make(map[string]MockUser)
	for _, u := range cfg.Owners {
		orgAdmins[strings.ToLower(u.Login)] = u
	}

	// orgMembers is the mutable set of all org members (login -> MockUser).
	// Seeded from cfg.Members ∪ cfg.Owners so that owners who are later demoted
	// to "member" still appear in the role=all listing rather than disappearing.
	orgMembers := make(map[string]MockUser, len(cfg.Members)+len(cfg.Owners))
	for _, u := range cfg.Members {
		orgMembers[strings.ToLower(u.Login)] = u
	}
	for _, u := range cfg.Owners {
		if _, exists := orgMembers[strings.ToLower(u.Login)]; !exists {
			orgMembers[strings.ToLower(u.Login)] = u
		}
	}

	// lookupUser finds a user by login across cfg.Members and cfg.Owners.
	lookupUser := func(login string) (MockUser, bool) {
		for _, u := range cfg.Members {
			if strings.EqualFold(u.Login, login) {
				return u, true
			}
		}
		for _, u := range cfg.Owners {
			if strings.EqualFold(u.Login, login) {
				return u, true
			}
		}
		// Unknown user: synthesise a minimal entry so the PUT still succeeds.
		return MockUser{Login: login, ID: 0}, true
	}

	// ---- org endpoint ----

	// GET /api/v3/orgs/{org}
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s", org), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{
			"login": org,
			"id":    1,
			"name":  org,
			"type":  "Organization",
		})
	})

	// ---- app endpoints ----

	// GET /api/v3/app  – NewAppClient() validation
	mux.HandleFunc("/api/v3/app", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{
			"id":   1,
			"slug": "mock-app",
			"name": "Mock GitHub App",
		})
	})

	// POST /api/v3/app/installations/{id}/access_tokens – NewInstallationClient()
	mux.HandleFunc("/api/v3/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/access_tokens") {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSONCreated(w, map[string]any{
			"token":      "mock-installation-token",
			"expires_at": "2099-01-01T00:00:00Z",
		})
	})

	// ---- org member endpoints ----

	// GET  /api/v3/orgs/{org}/members           (list members by role)
	// also used for IsMember: GET /api/v3/orgs/{org}/members/{user} (returns 204/404)
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/members", org), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		role := r.URL.Query().Get("role")
		var users []MockUser
		switch role {
		case "admin":
			stateMu.Lock()
			for _, u := range orgAdmins {
				users = append(users, u)
			}
			stateMu.Unlock()
		default:
			// role=all returns the full set of org members.  Use orgMembers (which
			// is seeded from cfg.Members ∪ cfg.Owners and stays stable across
			// promotions/demotions) then include any users who were promoted to
			// admin but were not in the initial seed (dynamically invited members).
			stateMu.Lock()
			for _, u := range orgMembers {
				users = append(users, u)
			}
			seen := make(map[string]struct{}, len(orgMembers))
			for k := range orgMembers {
				seen[k] = struct{}{}
			}
			for _, u := range orgAdmins {
				if _, exists := seen[strings.ToLower(u.Login)]; !exists {
					users = append(users, u)
				}
			}
			stateMu.Unlock()
		}
		result := make([]map[string]any, 0, len(users))
		for _, u := range users {
			result = append(result, userToMap(u))
		}
		writeJSON(w, result)
	})

	// /api/v3/orgs/{org}/members/{user} — IsMember check and DELETE
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/members/", org), func(w http.ResponseWriter, r *http.Request) {
		username := strings.TrimPrefix(r.URL.Path, fmt.Sprintf("/api/v3/orgs/%s/members/", org))
		switch r.Method {
		case http.MethodGet:
			// IsMember: return 204 if member, 404 otherwise.
			// Check orgMembers (the mutable set seeded from cfg.Members ∪ cfg.Owners
			// and updated by PUT /memberships) and orgAdmins (for dynamically
			// promoted users not in the initial seed).
			stateMu.Lock()
			_, isMember := orgMembers[strings.ToLower(username)]
			_, isAdmin := orgAdmins[strings.ToLower(username)]
			stateMu.Unlock()
			if isMember || isAdmin {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
		case http.MethodDelete:
			stateMu.Lock()
			delete(orgMembers, strings.ToLower(username))
			delete(orgAdmins, strings.ToLower(username))
			stateMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// GET /api/v3/orgs/{org}/outside_collaborators
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/outside_collaborators", org), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, []any{})
	})

	// GET /api/v3/orgs/{org}/invitations  (pending org invitations)
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/invitations", org), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, []any{})
	})

	// /api/v3/orgs/{org}/memberships/{user} — PUT to change role, GET to get membership
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/memberships/", org), func(w http.ResponseWriter, r *http.Request) {
		username := strings.TrimPrefix(r.URL.Path, fmt.Sprintf("/api/v3/orgs/%s/memberships/", org))
		switch r.Method {
		case http.MethodPut:
			var body struct {
				Role string `json:"role"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSONError(w, `{"message":"Problems parsing JSON"}`, http.StatusBadRequest)
				return
			}
			if body.Role == "" {
				body.Role = "member"
			}
			if strings.EqualFold(body.Role, "admin") {
				u, _ := lookupUser(username)
				stateMu.Lock()
				orgAdmins[strings.ToLower(username)] = u
				// Also ensure the user is in the members set.
				orgMembers[strings.ToLower(username)] = u
				stateMu.Unlock()
			} else {
				u, _ := lookupUser(username)
				stateMu.Lock()
				delete(orgAdmins, strings.ToLower(username))
				// Keep the user in orgMembers — demoted admins remain org members.
				orgMembers[strings.ToLower(username)] = u
				stateMu.Unlock()
			}
			writeJSON(w, map[string]any{"state": "active", "role": body.Role})
		case http.MethodGet:
			stateMu.Lock()
			_, isAdmin := orgAdmins[strings.ToLower(username)]
			stateMu.Unlock()
			role := "member"
			if isAdmin {
				role = "admin"
			}
			writeJSON(w, map[string]any{"state": "active", "role": role})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// GET /api/v3/user/memberships/orgs/{org}
	mux.HandleFunc(fmt.Sprintf("/api/v3/user/memberships/orgs/%s", org), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{"state": "active", "role": "member"})
	})

	// ---- teams ----

	// GET  /api/v3/orgs/{org}/teams
	// POST /api/v3/orgs/{org}/teams
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/teams", org), func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			stateMu.Lock()
			snapshot := make([]MockTeam, len(teams))
			copy(snapshot, teams)
			stateMu.Unlock()

			// Honour per_page / page query params so callers that paginate
			// (e.g. github_fetch_teams_json in e2e.sh) terminate correctly.
			perPage := 100
			if pp := r.URL.Query().Get("per_page"); pp != "" {
				if n, err := strconv.Atoi(pp); err == nil && n > 0 {
					perPage = n
				}
			}
			page := 1
			if p := r.URL.Query().Get("page"); p != "" {
				if n, err := strconv.Atoi(p); err == nil && n > 0 {
					page = n
				}
			}
			start := (page - 1) * perPage
			if start >= len(snapshot) {
				writeJSON(w, []map[string]any{})
				return
			}
			end := start + perPage
			if end > len(snapshot) {
				end = len(snapshot)
			}
			result := make([]map[string]any, 0, end-start)
			for _, team := range snapshot[start:end] {
				result = append(result, teamToMap(team))
			}
			writeJSON(w, result)
		case http.MethodPost:
			var body struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSONError(w, `{"message":"Problems parsing JSON"}`, http.StatusBadRequest)
				return
			}
			teamSlugNew := slug.Make(body.Name)
			if teamSlugNew == "" {
				teamSlugNew = "new-team"
			}
			stateMu.Lock()
			for _, t := range teams {
				if t.Slug == teamSlugNew {
					stateMu.Unlock()
					writeJSONError(w, `{"message":"Validation Failed","errors":[{"resource":"Team","code":"already_exists"}]}`, http.StatusUnprocessableEntity)
					return
				}
			}
			id := nextTeamID
			nextTeamID++
			teams = append(teams, MockTeam{ID: id, Name: body.Name, Slug: teamSlugNew})
			stateMu.Unlock()
			writeJSONCreated(w, map[string]any{"id": id, "name": body.Name, "slug": teamSlugNew})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// /api/v3/orgs/{org}/teams/{slug}[/...] — team detail, members, memberships, repos
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/teams/", org), func(w http.ResponseWriter, r *http.Request) {
		prefix := fmt.Sprintf("/api/v3/orgs/%s/teams/", org)
		remainder := strings.TrimPrefix(r.URL.Path, prefix)
		parts := strings.SplitN(remainder, "/", 2)
		teamSlug := parts[0]
		var subPath string
		if len(parts) > 1 {
			subPath = parts[1]
		}

		switch {
		// DELETE /api/v3/orgs/{org}/teams/{slug}
		case subPath == "" && r.Method == http.MethodDelete:
			stateMu.Lock()
			// Find the target team; reject enterprise teams with 422 before deleting.
			var targetTeam *MockTeam
			for i := range teams {
				if teams[i].Slug == teamSlug {
					targetTeam = &teams[i]
					break
				}
			}
			if targetTeam == nil {
				stateMu.Unlock()
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			if targetTeam.teamType() == "enterprise" {
				stateMu.Unlock()
				writeJSONError(w, `{"message":"An enterprise team may not be managed through the organization API"}`, http.StatusUnprocessableEntity)
				return
			}
			var newTeams []MockTeam
			for _, t := range teams {
				if t.Slug != teamSlug {
					newTeams = append(newTeams, t)
				}
			}
			teams = newTeams
			delete(teamMembers, teamSlug)
			for repoName, perms := range teamRepoPerms {
				var newPerms []MockTeamWithPermission
				for _, tp := range perms {
					if tp.Slug != teamSlug {
						newPerms = append(newPerms, tp)
					}
				}
				teamRepoPerms[repoName] = newPerms
			}
			stateMu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		// GET /api/v3/orgs/{org}/teams/{slug}
		case subPath == "" && r.Method == http.MethodGet:
			stateMu.Lock()
			snapshot := make([]MockTeam, len(teams))
			copy(snapshot, teams)
			stateMu.Unlock()
			for _, team := range snapshot {
				if team.Slug == teamSlug {
					writeJSON(w, teamToMap(team))
					return
				}
			}
			writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)

		// GET /api/v3/orgs/{org}/teams/{slug}/members
		case subPath == "members" && r.Method == http.MethodGet:
			stateMu.Lock()
			exists := teamExists(teamSlug)
			members := make([]MockUser, len(teamMembers[teamSlug]))
			copy(members, teamMembers[teamSlug])
			stateMu.Unlock()
			if !exists {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			result := make([]map[string]any, 0, len(members))
			for _, u := range members {
				result = append(result, userToMap(u))
			}
			writeJSON(w, result)

		// PUT/DELETE/GET /api/v3/orgs/{org}/teams/{slug}/memberships/{user}
		case strings.HasPrefix(subPath, "memberships/"):
			username := strings.TrimPrefix(subPath, "memberships/")
			switch r.Method {
			case http.MethodGet:
				// Return membership state if user is in the team, 404 otherwise.
				stateMu.Lock()
				found := false
				for _, m := range teamMembers[teamSlug] {
					if strings.EqualFold(m.Login, username) {
						found = true
						break
					}
				}
				stateMu.Unlock()
				if found {
					writeJSON(w, map[string]any{"state": "active", "role": "member"})
				} else {
					writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				}
			case http.MethodPut:
				u, _ := lookupUser(username)
				stateMu.Lock()
				if !teamExists(teamSlug) {
					stateMu.Unlock()
					writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
					return
				}
				// Add only if not already present.
				found := false
				for _, m := range teamMembers[teamSlug] {
					if strings.EqualFold(m.Login, username) {
						found = true
						break
					}
				}
				if !found {
					teamMembers[teamSlug] = append(teamMembers[teamSlug], u)
				}
				stateMu.Unlock()
				writeJSON(w, map[string]any{"state": "active", "role": "member"})
			case http.MethodDelete:
				stateMu.Lock()
				var newList []MockUser
				for _, m := range teamMembers[teamSlug] {
					if !strings.EqualFold(m.Login, username) {
						newList = append(newList, m)
					}
				}
				teamMembers[teamSlug] = newList
				stateMu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}

		// PUT/DELETE /api/v3/orgs/{org}/teams/{slug}/repos/{owner}/{repo}
		case strings.HasPrefix(subPath, "repos/"):
			// subPath is "repos/{owner}/{repo}" — strip the owner segment too.
			repoPath := strings.TrimPrefix(subPath, "repos/")
			repoParts := strings.SplitN(repoPath, "/", 2)
			if len(repoParts) < 2 {
				http.NotFound(w, r)
				return
			}
			repoName := repoParts[1]
			switch r.Method {
			case http.MethodPut:
				var body struct {
					Permission string `json:"permission"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					writeJSONError(w, `{"message":"Problems parsing JSON"}`, http.StatusBadRequest)
					return
				}
				if body.Permission == "" {
					body.Permission = "pull"
				}
				stateMu.Lock()
				// Validate the repo exists; mirror real GitHub 404 behaviour for
				// unknown repositories.  Team existence is not validated here
				// because seeded teams may be deleted by other concurrent
				// reconcilers during the test suite, causing spurious 404s.
				repoEntry := lookupRepo(repoName)
				if repoEntry == nil {
					stateMu.Unlock()
					writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
					return
				}
				// Reject team-repo mutations on archived or disabled repositories.
				if repoEntry.Archived || repoEntry.Disabled {
					stateMu.Unlock()
					writeJSONError(w, `{"message":"Repository is archived."}`, http.StatusUnprocessableEntity)
					return
				}
				// Reject team-repo mutations on locked repositories.
				if repoEntry.Locked {
					stateMu.Unlock()
					writeJSONError(w, `{"message":"Validation Failed","errors":[{"resource":"TeamRepository","field":"data","code":"unprocessable","message":"This repository is locked and cannot be modified."}]}`, http.StatusUnprocessableEntity)
					return
				}
				perms := teamRepoPerms[repoName]
				found := false
				for i, tp := range perms {
					if tp.Slug == teamSlug {
						perms[i].Permission = body.Permission
						found = true
						break
					}
				}
				if !found {
					// Look up the team ID.
					var teamID int64
					for _, t := range teams {
						if t.Slug == teamSlug {
							teamID = t.ID
							break
						}
					}
					perms = append(perms, MockTeamWithPermission{Slug: teamSlug, ID: teamID, Permission: body.Permission})
				}
				teamRepoPerms[repoName] = perms
				stateMu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			case http.MethodDelete:
				stateMu.Lock()
				// Reject team-repo mutations on archived or disabled repositories.
				if repoEntry := lookupRepo(repoName); repoEntry != nil && (repoEntry.Archived || repoEntry.Disabled) {
					stateMu.Unlock()
					writeJSONError(w, `{"message":"Repository is archived."}`, http.StatusUnprocessableEntity)
					return
				}
				var newPerms []MockTeamWithPermission
				for _, tp := range teamRepoPerms[repoName] {
					if tp.Slug != teamSlug {
						newPerms = append(newPerms, tp)
					}
				}
				teamRepoPerms[repoName] = newPerms
				stateMu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}

		default:
			msg, _ := json.Marshal(map[string]string{"message": fmt.Sprintf("mock: unhandled team path: %s %s/%s", r.Method, teamSlug, subPath)})
			writeJSONError(w, string(msg), http.StatusNotFound)
		}
	})

	// ---- repos ----

	// GET  /api/v3/orgs/{org}/repos  (list org repos)
	// POST /api/v3/orgs/{org}/repos  (create repo)
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/repos", org), func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			stateMu.Lock()
			snapshot := make([]MockRepo, len(repos))
			copy(snapshot, repos)
			stateMu.Unlock()
			// Honour per_page/page so a client that pages until it sees an empty
			// array (internal/facts.ListRepos does exactly this) terminates. A
			// handler that ignored page and returned the full list on every page
			// would loop that client forever. Defaults mirror the GitHub API
			// (per_page=30, page=1); an out-of-range page yields an empty array.
			perPage := 30
			if v, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && v > 0 {
				perPage = v
			}
			page := 1
			if v, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && v > 0 {
				page = v
			}
			start := (page - 1) * perPage
			end := start + perPage
			if start > len(snapshot) {
				start = len(snapshot)
			}
			if end > len(snapshot) {
				end = len(snapshot)
			}
			pageRepos := snapshot[start:end]
			result := make([]map[string]any, 0, len(pageRepos))
			for _, repo := range pageRepos {
				entry := map[string]any{
					"name":       repo.Name,
					"private":    repo.repoVisibility() != "public",
					"visibility": repo.repoVisibility(),
					"full_name":  fmt.Sprintf("%s/%s", org, repo.Name),
					"archived":   repo.Archived,
					"disabled":   repo.Disabled,
				}
				if sa := repo.securityAnalysisBlock(); sa != nil {
					entry["security_and_analysis"] = sa
				}
				result = append(result, entry)
			}
			writeJSON(w, result)
		case http.MethodPost:
			var body struct {
				Name       string `json:"name"`
				Private    bool   `json:"private"`
				Visibility string `json:"visibility"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSONError(w, `{"message":"Problems parsing JSON"}`, http.StatusBadRequest)
				return
			}
			if body.Name == "" {
				body.Name = "new-repo"
			}
			// Normalise visibility/private consistency.
			if body.Visibility == "" {
				if body.Private {
					body.Visibility = "private"
				} else {
					body.Visibility = "public"
				}
			}
			// Reject unknown visibility values the same way real GitHub does.
			switch body.Visibility {
			case "public", "private", "internal":
				// valid
			default:
				writeJSONError(w, `{"message":"Validation Failed","errors":[{"resource":"Repository","field":"visibility","code":"invalid"}]}`, http.StatusUnprocessableEntity)
				return
			}
			// Derive private from visibility so they are always consistent,
			// regardless of what the caller sent.
			body.Private = body.Visibility != "public"
			stateMu.Lock()
			if lookupRepo(body.Name) != nil {
				stateMu.Unlock()
				writeJSONError(w, `{"message":"Validation Failed","errors":[{"resource":"Repository","code":"already_exists"}]}`, http.StatusUnprocessableEntity)
				return
			}
			repos = append(repos, MockRepo{Name: body.Name, Private: body.Private, Visibility: body.Visibility})
			stateMu.Unlock()
			writeJSONCreated(w, map[string]any{
				"name":       body.Name,
				"private":    body.Private,
				"visibility": body.Visibility,
				"full_name":  fmt.Sprintf("%s/%s", org, body.Name),
			})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// /api/v3/repos/{org}/{repo}[/...]
	mux.HandleFunc(fmt.Sprintf("/api/v3/repos/%s/", org), func(w http.ResponseWriter, r *http.Request) {
		prefix := fmt.Sprintf("/api/v3/repos/%s/", org)
		remainder := strings.TrimPrefix(r.URL.Path, prefix)
		parts := strings.SplitN(remainder, "/", 2)
		repoName := parts[0]
		var subPath string
		if len(parts) > 1 {
			subPath = parts[1]
		}

		stateMu.Lock()
		repoEntry := lookupRepo(repoName)
		var repoSnapshot *MockRepo
		if repoEntry != nil {
			cp := *repoEntry
			repoSnapshot = &cp
		}
		stateMu.Unlock()

		switch {
		// Fault injection: when ProbeFailStatus is set, every fact probe for this
		// repo returns that status, driving the gatherer's per-repo "undetermined"
		// (fail-safe include) path. Placed first so it pre-empts the real handlers.
		case repoSnapshot != nil && repoSnapshot.ProbeFailStatus != 0 &&
			(subPath == "languages" ||
				strings.HasPrefix(subPath, "code-scanning/") ||
				strings.HasPrefix(subPath, "contents/")):
			writeJSONError(w, `{"message":"mock: injected probe failure"}`, repoSnapshot.ProbeFailStatus)

		// GET /api/v3/repos/{org}/{repo}
		case subPath == "" && r.Method == http.MethodGet:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			writeJSON(w, map[string]any{
				"name":       repoSnapshot.Name,
				"private":    repoSnapshot.repoVisibility() != "public",
				"visibility": repoSnapshot.repoVisibility(),
				"full_name":  fmt.Sprintf("%s/%s", org, repoSnapshot.Name),
				"archived":   repoSnapshot.Archived,
				"disabled":   repoSnapshot.Disabled,
			})

		// DELETE /api/v3/repos/{org}/{repo}
		case subPath == "" && r.Method == http.MethodDelete:
			stateMu.Lock()
			var newRepos []MockRepo
			for _, rp := range repos {
				if rp.Name != repoName {
					newRepos = append(newRepos, rp)
				}
			}
			repos = newRepos
			delete(teamRepoPerms, repoName)
			stateMu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		// GET /api/v3/repos/{org}/{repo}/teams
		case subPath == "teams" && r.Method == http.MethodGet:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			stateMu.Lock()
			perms := make([]MockTeamWithPermission, len(teamRepoPerms[repoName]))
			copy(perms, teamRepoPerms[repoName])
			stateMu.Unlock()
			result := make([]map[string]any, 0, len(perms))
			for _, tp := range perms {
				result = append(result, map[string]any{
					"id":         tp.ID,
					"slug":       tp.Slug,
					"name":       tp.Slug,
					"permission": tp.Permission,
				})
			}
			writeJSON(w, result)

		// GET /api/v3/repos/{org}/{repo}/collaborators
		case subPath == "collaborators" && r.Method == http.MethodGet:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			writeJSON(w, []any{})

		// DELETE /api/v3/repos/{org}/{repo}/collaborators/{user}
		case strings.HasPrefix(subPath, "collaborators/") && r.Method == http.MethodDelete:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)

		// GET /api/v3/repos/{org}/{repo}/languages  (facts: isCode probe)
		case subPath == "languages" && r.Method == http.MethodGet:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			langs := repoSnapshot.Languages
			if langs == nil {
				langs = map[string]int{}
			}
			writeJSON(w, langs)

		// GET /api/v3/repos/{org}/{repo}/code-scanning/default-setup  (facts: hasCodeQL (a))
		case subPath == "code-scanning/default-setup" && r.Method == http.MethodGet:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			state := repoSnapshot.CodeQLDefaultSetupState
			if state == "" {
				state = "not-configured"
			}
			writeJSON(w, map[string]any{"state": state})

		// GET /api/v3/repos/{org}/{repo}/code-scanning/analyses  (facts: hasCodeScanningAnalysis)
		case subPath == "code-scanning/analyses" && r.Method == http.MethodGet:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			n := repoSnapshot.CodeQLAnalyses
			analyses := make([]map[string]any, 0, n)
			for i := 0; i < n; i++ {
				analyses = append(analyses, map[string]any{"id": i + 1})
			}
			writeJSON(w, analyses)

		// GET /api/v3/repos/{org}/{repo}/contents/{path}  (facts: dep-updater, hyperspace, codeql workflow dir)
		case strings.HasPrefix(subPath, "contents/") && r.Method == http.MethodGet:
			if repoSnapshot == nil {
				writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
				return
			}
			contentsPath := strings.TrimPrefix(subPath, "contents/")
			serveMockContents(w, repoSnapshot, contentsPath)

		default:
			msg, _ := json.Marshal(map[string]string{"message": fmt.Sprintf("mock: unhandled repos path: %s %s/%s", r.Method, repoName, subPath)})
			writeJSONError(w, string(msg), http.StatusNotFound)
		}
	})

	// ---- rulesets ----

	// rulesets is a mutable copy of cfg.Rulesets so that POST can add entries.
	rulesets := make([]MockRuleset, len(cfg.Rulesets))
	copy(rulesets, cfg.Rulesets)
	nextRulesetID := int64(1)
	for _, rs := range rulesets {
		if rs.ID >= nextRulesetID {
			nextRulesetID = rs.ID + 1
		}
	}

	// GET  /api/v3/orgs/{org}/rulesets          — list all rulesets
	// POST /api/v3/orgs/{org}/rulesets           — create a ruleset
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/rulesets", org), func(w http.ResponseWriter, r *http.Request) {
		stateMu.Lock()
		defer stateMu.Unlock()

		switch r.Method {
		case http.MethodGet:
			result := make([]map[string]any, 0, len(rulesets))
			for _, rs := range rulesets {
				result = append(result, map[string]any{
					"id":          rs.ID,
					"name":        rs.Name,
					"source_type": "Organization",
					"source":      org,
				})
			}
			writeJSON(w, result)
		case http.MethodPost:
			var body rulesetWriteBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
				writeJSONError(w, `{"message":"invalid request body"}`, http.StatusBadRequest)
				return
			}
			id := nextRulesetID
			nextRulesetID++
			rulesets = append(rulesets, MockRuleset{ID: id, Name: body.Name, Include: body.include()})
			if cfg.OnRulesetWrite != nil {
				cfg.OnRulesetWrite(id, body.include())
			}
			writeJSONCreated(w, map[string]any{"id": id, "name": body.Name, "enforcement": body.Enforcement})
		default:
			writeJSONError(w, `{"message":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	})

	// GET    /api/v3/orgs/{org}/rulesets/{id}    — get one ruleset
	// PUT    /api/v3/orgs/{org}/rulesets/{id}    — update a ruleset
	// DELETE /api/v3/orgs/{org}/rulesets/{id}    — delete a ruleset
	mux.HandleFunc(fmt.Sprintf("/api/v3/orgs/%s/rulesets/", org), func(w http.ResponseWriter, r *http.Request) {
		rawID := strings.TrimPrefix(r.URL.Path, fmt.Sprintf("/api/v3/orgs/%s/rulesets/", org))
		// Strip trailing path segments (e.g. /history).
		rawID = strings.Split(rawID, "/")[0]
		if rawID == "" {
			writeJSONError(w, `{"message":"missing ruleset id"}`, http.StatusBadRequest)
			return
		}

		var id int64
		if _, err := fmt.Sscan(rawID, &id); err != nil {
			writeJSONError(w, `{"message":"invalid ruleset id"}`, http.StatusBadRequest)
			return
		}

		stateMu.Lock()
		defer stateMu.Unlock()

		switch r.Method {
		case http.MethodGet:
			for _, rs := range rulesets {
				if rs.ID == id {
					writeJSON(w, rulesetToMap(rs, org))
					return
				}
			}
			writeJSONError(w, `{"message":"ruleset not found"}`, http.StatusNotFound)
		case http.MethodPut:
			var body rulesetWriteBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSONError(w, `{"message":"invalid request body"}`, http.StatusBadRequest)
				return
			}
			for i, rs := range rulesets {
				if rs.ID == id {
					if body.Name != "" {
						rulesets[i].Name = body.Name
					}
					// Persist the pushed include list so a subsequent GET reflects live
					// state (drift / drop-ratchet logic reads it back via provider.Get).
					rulesets[i].Include = body.include()
					if cfg.OnRulesetWrite != nil {
						cfg.OnRulesetWrite(id, body.include())
					}
					writeJSON(w, map[string]any{"id": rulesets[i].ID, "name": rulesets[i].Name, "enforcement": body.Enforcement})
					return
				}
			}
			writeJSONError(w, `{"message":"ruleset not found"}`, http.StatusNotFound)
		case http.MethodDelete:
			for i, rs := range rulesets {
				if rs.ID == id {
					rulesets = append(rulesets[:i], rulesets[i+1:]...)
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			writeJSONError(w, `{"message":"ruleset not found"}`, http.StatusNotFound)
		default:
			writeJSONError(w, `{"message":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	})

	// ---- users ----

	// GET /api/v3/users/{username}
	mux.HandleFunc("/api/v3/users/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		username := strings.TrimPrefix(r.URL.Path, "/api/v3/users/")
		for _, u := range cfg.Members {
			if strings.EqualFold(u.Login, username) {
				writeJSON(w, userToMap(u))
				return
			}
		}
		for _, u := range cfg.Owners {
			if strings.EqualFold(u.Login, username) {
				writeJSON(w, userToMap(u))
				return
			}
		}
		writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})

	// GET /api/v3/user/{id}  — GetByID
	// Also handles /api/v3/user/memberships/ (returns 404 for sub-paths)
	mux.HandleFunc("/api/v3/user/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v3/user/")
		// delegate /user/memberships/... to the registered handler above
		if strings.HasPrefix(path, "memberships/") {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		idStr := path
		for _, u := range cfg.Members {
			if fmt.Sprintf("%d", u.ID) == idStr {
				writeJSON(w, userToMap(u))
				return
			}
		}
		for _, u := range cfg.Owners {
			if fmt.Sprintf("%d", u.ID) == idStr {
				writeJSON(w, userToMap(u))
				return
			}
		}
		writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
	})

	// ---- GraphQL ----

	// POST /api/graphql  — serves the two-query pattern used by ExtendedListGraphQL:
	//   1. orgTeamsWithReposQuery  (variables contain "teamCursor")  → organization.teams shape
	//   2. teamReposQuery          (variables contain "teamSlug")    → organization.team shape
	//   3. orgReposQuery           (neither above)                   → organization.repositories shape
	mux.HandleFunc("/api/graphql", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Decode the request to inspect the variables map.
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		stateMu.Lock()
		reposSnap := make([]MockRepo, len(repos))
		copy(reposSnap, repos)
		teamsSnap := make([]MockTeam, len(teams))
		copy(teamsSnap, teams)
		permsSnap := make(map[string][]MockTeamWithPermission, len(teamRepoPerms))
		for k, v := range teamRepoPerms {
			cp := make([]MockTeamWithPermission, len(v))
			copy(cp, v)
			permsSnap[k] = cp
		}
		stateMu.Unlock()

		_, hasTeamCursor := req.Variables["teamCursor"]
		_, hasTeamSlug := req.Variables["teamSlug"]

		switch {
		case hasTeamSlug:
			// teamReposQuery — single-team overflow pagination. Return an empty page;
			// the mock never seeds teams with >100 repos so this path is not exercised
			// in controller tests.
			resp := map[string]any{
				"data": map[string]any{
					"organization": map[string]any{
						"team": map[string]any{
							"repositories": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
								"edges":    []any{},
							},
						},
					},
				},
			}
			writeJSON(w, resp)

		case hasTeamCursor:
			// orgTeamsWithReposQuery — build a team → repo edges map from teamRepoPerms.
			// Invert permsSnap (repoName→teams) into teamSlug→[]repoEdge.
			teamRepoEdges := make(map[string][]map[string]any)
			for repoName, perms := range permsSnap {
				for _, tp := range perms {
					teamRepoEdges[tp.Slug] = append(teamRepoEdges[tp.Slug], map[string]any{
						"permission": restPermissionToGraphQL(tp.Permission),
						"node":       map[string]any{"name": repoName},
					})
				}
			}
			// Build nodes — one entry per known team slug (union of seeded teams + perms).
			seen := make(map[string]bool)
			teamNodes := []map[string]any{}
			for _, t := range teamsSnap {
				if seen[t.Slug] {
					continue
				}
				seen[t.Slug] = true
				edges := teamRepoEdges[t.Slug]
				if edges == nil {
					edges = []map[string]any{}
				}
				teamNodes = append(teamNodes, map[string]any{
					"slug": t.Slug,
					"repositories": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"edges":    edges,
					},
				})
			}
			// Also emit nodes for team slugs that appear only in teamRepoPerms
			// (e.g. teams created dynamically via REST and not seeded in cfg.Teams).
			for slug, edges := range teamRepoEdges {
				if seen[slug] {
					continue
				}
				seen[slug] = true
				teamNodes = append(teamNodes, map[string]any{
					"slug": slug,
					"repositories": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
						"edges":    edges,
					},
				})
			}
			resp := map[string]any{
				"data": map[string]any{
					"organization": map[string]any{
						"teams": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes":    teamNodes,
						},
					},
				},
			}
			writeJSON(w, resp)

		default:
			// orgReposQuery — metadata only, no teams field.
			nodes := make([]map[string]any, 0, len(reposSnap))
			for _, repo := range reposSnap {
				nodes = append(nodes, map[string]any{
					"name":       repo.Name,
					"visibility": strings.ToUpper(repo.repoVisibility()),
					"isArchived": repo.Archived,
					"isDisabled": repo.Disabled,
				})
			}
			resp := map[string]any{
				"data": map[string]any{
					"organization": map[string]any{
						"repositories": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes":    nodes,
						},
					},
				},
			}
			writeJSON(w, resp)
		}
	})
}

// restPermissionToGraphQL converts a REST permission string (push, pull, admin, maintain, triage)
// to the GraphQL RepositoryPermission enum value (WRITE, READ, ADMIN, MAINTAIN, TRIAGE).
func restPermissionToGraphQL(p string) string {
	switch p {
	case "push":
		return "WRITE"
	case "pull":
		return "READ"
	case "admin", "admin-ondemand":
		return "ADMIN"
	case "maintain":
		return "MAINTAIN"
	case "triage":
		return "TRIAGE"
	default:
		return strings.ToUpper(p)
	}
}

// userToMap converts a MockUser to a JSON-serialisable map with the field
// shapes that go-github v85 expects.
func userToMap(u MockUser) map[string]any {
	return map[string]any{
		"id":    u.ID,
		"login": u.Login,
		"type":  "User",
	}
}

// teamToMap converts a MockTeam into the JSON map shape go-github expects.
func teamToMap(team MockTeam) map[string]any {
	return map[string]any{
		"id":   team.ID,
		"name": team.Name,
		"slug": team.Slug,
		"type": team.teamType(),
	}
}

func (r MockRepo) repoVisibility() string {
	if r.Visibility != "" {
		return r.Visibility
	}
	if r.Private {
		return "private"
	}
	return "public"
}

// securityAnalysisBlock returns the security_and_analysis sub-object for the
// org-repos listing, or nil when the repo is configured to omit it (simulating a
// GHES that drops the block — which the facts gatherer hard-fails on). An empty
// status is reported as "disabled" so a repo that simply has GHAS/secret-scanning
// off still yields a PRESENT block.
func (r MockRepo) securityAnalysisBlock() map[string]any {
	if r.OmitSecurityAnalysis {
		return nil
	}
	status := func(s string) string {
		if s == "" {
			return "disabled"
		}
		return s
	}
	return map[string]any{
		"advanced_security": map[string]any{"status": status(r.GHASStatus)},
		"secret_scanning":   map[string]any{"status": status(r.SecretScanningStatus)},
	}
}

// serveMockContents answers the Contents API for the facts probes. It models
// exactly the three shapes internal/facts requests:
//
//   - directory ".github/workflows": a JSON array of {name,type} entries. A
//     codeql.yml file entry is present iff CodeQLWorkflowFile is set, so the
//     advanced-setup CodeQL probe (listDir) can find it. A missing dir 404s.
//   - file ".hyperspace/pull_request_bot.json": a file object whose base64
//     content enables auto review iff HyperspaceReview is set; else 404.
//   - any dep-updater candidate file listed in DepUpdaterFiles: a minimal file
//     object (the gatherer only checks 200-vs-404 for these); else 404.
//
// Anything else 404s, matching the real "config absent" contract the probes rely
// on (a genuine 404 is a definite false; other errors would be fail-safe).
func serveMockContents(w http.ResponseWriter, repo *MockRepo, contentsPath string) {
	fileObject := func(body string) map[string]any {
		return map[string]any{
			"type":     "file",
			"encoding": "base64",
			"content":  base64.StdEncoding.EncodeToString([]byte(body)),
		}
	}

	switch {
	case contentsPath == ".github/workflows":
		// Directory listing. Only emit a codeql workflow file when configured.
		entries := []map[string]any{}
		if repo.CodeQLWorkflowFile {
			entries = append(entries, map[string]any{"name": "codeql.yml", "type": "file"})
		}
		// A couple of unrelated files so the dir is non-empty and the codeql
		// detection is a real substring match, not "only entry".
		entries = append(entries, map[string]any{"name": "ci.yml", "type": "file"})
		writeJSON(w, entries)
		return

	case contentsPath == ".hyperspace/pull_request_bot.json":
		if !repo.HyperspaceReview {
			writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		writeJSON(w, fileObject(`{"features":{"review":{"auto_generate_review":true}}}`))
		return

	default:
		// Dep-updater candidate files: present iff listed.
		for _, f := range repo.DepUpdaterFiles {
			if f == contentsPath {
				writeJSON(w, fileObject("# mock dep-updater config\n"))
				return
			}
		}
		writeJSONError(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	// Encode errors are ignored: headers are already committed and we cannot
	// send an error response at this point without corrupting the stream.
	_ = json.NewEncoder(w).Encode(v)
}

// writeJSONError writes an error response with Content-Type: application/json.
// This mirrors the real GitHub API which returns JSON bodies on errors, allowing
// go-github's error-response decoder to parse the message field.
func writeJSONError(w http.ResponseWriter, body string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// writeJSONCreated writes a 201 Created response with a JSON body.
// Content-Type must be set before WriteHeader; this helper ensures correct ordering.
// Encode errors are silently ignored because headers are already committed by the
// time Encode writes the body and there is no way to signal the error to the client.
func writeJSONCreated(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(v)
}
