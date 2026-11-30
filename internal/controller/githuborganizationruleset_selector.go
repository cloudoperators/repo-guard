// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
	"github.com/cloudoperators/repo-guard/internal/github"
	"github.com/cloudoperators/repo-guard/internal/reposelect"
)

const (
	// rulesetLabelForceRulesetTargets bypasses the drop-ratchet and empty-scan
	// guards when set to "true", allowing a large removal or a zero-repo result to
	// be written. Use only to recover from a deliberate policy change.
	rulesetLabelForceRulesetTargets = "repo-guard.cloudoperators.dev/forceRulesetTargets"
)

const (
	// defaultMaxTargets caps the computed include-list size. Mirrors the
	// reconciler's defaultMaxNameTargets: beyond this, name-list targeting is the
	// wrong tool and the controller refuses to write rather than truncate policy.
	defaultMaxTargets = 1500
	// defaultDropThresholdPercent refuses a recompute that would remove more than
	// this percentage of the current include list unless forced.
	defaultDropThresholdPercent = 20
)

// errSelectorNotReady is returned by runSelector when no GithubOrgRepository
// CRs exist yet. The caller should requeue without backoff rather than marking
// the ruleset Failed, because the repo controller is still performing its first
// scan. Using a distinct type avoids string-matching and prevents controller-runtime
// exponential backoff from delaying recovery.
type errSelectorNotReady struct{ msg string }

func (e *errSelectorNotReady) Error() string { return e.msg }

// gatheredRepo is a repo's facts plus whether classification failed. An
// undetermined repo triggers the fail-safe fallback in computeTargets and is
// never cached as good.
type gatheredRepo struct {
	repo         facts.RepoFacts
	undetermined bool
}

// selectionResult carries the outcome of a selector evaluation back to the
// Reconcile caller: the computed include list and the observability counts the
// status closure stamps.
type selectionResult struct {
	targets      []string
	matched      int
	undetermined int
	scannedAt    time.Time
}

// computeTargets evaluates the selector against gathered facts and returns the
// sorted include list, applying the fail-safe fallback per repo. Ported from
// ruleset-reconciler's reconcile() target-computation loop (one CR == one
// ruleset, so the per-ruleset loop collapses away):
//   - a repo in sel.Exclude is never included, even via the fail-safe fallback;
//   - an undetermined repo is fail-safe-included. In the reconciler this was
//     "keep current membership OR fail-safe-include if the condition can match";
//     here the selector is always present (this path only runs when
//     spec.repositorySelector != nil), so a selector can always match and the
//     two cases collapse to "always include" — the stricter, keep-enforcement
//     direction. The drop-ratchet guard in the caller (which does use the live
//     current set) still protects against a bad scan removing real members.
//   - a determined repo is included iff the predicate tree matches.
func computeTargets(sel *v1.RepositorySelector, gathered []gatheredRepo) (targets []string, matched, undetermined int) {
	excluded := make(map[string]bool, len(sel.Exclude))
	for _, n := range sel.Exclude {
		excluded[n] = true
	}
	for _, g := range gathered {
		if excluded[g.repo.Name] {
			continue
		}
		if g.undetermined {
			undetermined++
			targets = append(targets, g.repo.Name)
			continue
		}
		if reposelect.Matches(sel.Match, g.repo) {
			matched++
			targets = append(targets, g.repo.Name)
		}
	}
	sort.Strings(targets)
	return targets, matched, undetermined
}

// currentIncludes returns the live repository_name.include set of the managed
// ruleset (drift correction uses live GitHub state, not a status mirror). Empty
// when the ruleset has not been created/adopted yet.
func currentIncludes(ctx context.Context, provider github.RulesetProvider, rulesetID *int64) (map[string]bool, []string, error) {
	if rulesetID == nil {
		return map[string]bool{}, nil, nil
	}
	rs, err := provider.Get(ctx, *rulesetID)
	if err != nil {
		return nil, nil, err
	}
	var list []string
	if rs != nil && rs.Conditions != nil && rs.Conditions.RepositoryName != nil {
		list = rs.Conditions.RepositoryName.Include
	}
	set := make(map[string]bool, len(list))
	for _, n := range list {
		set[n] = true
	}
	return set, list, nil
}

// applySelectorToSpec overrides the in-memory spec's
// conditions.repositoryName.include (and exclude) with the computed targets so
// SpecToGitHub's PUT emits them. This mutates only the in-memory snapshot; it is
// never persisted back to the CR spec. refName/protected are preserved.
func applySelectorToSpec(rs *v1.GithubOrganizationRuleset, targets []string) {
	if rs.Spec.Conditions == nil {
		rs.Spec.Conditions = &v1.RulesetConditions{}
	}
	if rs.Spec.Conditions.RepositoryName == nil {
		rs.Spec.Conditions.RepositoryName = &v1.RulesetRepositoryNameCondition{}
	}
	rs.Spec.Conditions.RepositoryName.Include = targets
	// The selector's Exclude is applied during target computation (those repos are
	// already absent from targets); do not also push it as a GitHub-side exclude,
	// which would change ruleset semantics for repos outside the include set.
}

// diffCounts returns how many names are removed (in current, not in next).
func removedCount(current []string, next []string) int {
	nextSet := make(map[string]bool, len(next))
	for _, n := range next {
		nextSet[n] = true
	}
	removed := 0
	for _, n := range current {
		if !nextSet[n] {
			removed++
		}
	}
	return removed
}

// runSelector executes the full fact-based selection for one CR: read facts
// from GithubOrgRepository CRs, read the live current include set, compute the
// target set, and apply the maxTargets / drop-ratchet / empty-scan guards. It
// returns the computed targets and observability counts, or an error that
// Reconcile turns into a Failed status (or a rate-limit requeue). It does NOT
// mutate the spec — the caller applies the targets via applySelectorToSpec once
// guards pass.
func (r *GithubOrganizationRulesetReconciler) runSelector(
	ctx context.Context,
	rs *v1.GithubOrganizationRuleset,
	githubName, org string,
	provider github.RulesetProvider,
) (*selectionResult, error) {
	sel := rs.Spec.RepositorySelector
	force := rs.Labels[rulesetLabelForceRulesetTargets] == rulesetLabelEnabled

	maxTargets := sel.MaxTargets
	if maxTargets <= 0 {
		maxTargets = defaultMaxTargets
	}
	dropPct := sel.DropThresholdPercent
	if dropPct <= 0 {
		dropPct = defaultDropThresholdPercent
	}

	// Read facts from GithubOrgRepository CRs instead of calling GitHub directly.
	// The GithubOrgRepository controller owns the scan cadence; the ruleset
	// controller is purely a consumer. A missing or stale CR is treated as
	// Undetermined (fail-safe include) by computeTargets.
	var repoList v1.GithubOrgRepositoryList
	if err := r.List(ctx, &repoList, client.InNamespace(rs.Namespace),
		client.MatchingLabels{
			orgRepoLabelGithubName: githubName,
			orgRepoLabelOrg:        org,
		}); err != nil {
		return nil, fmt.Errorf("list GithubOrgRepository CRs: %w", err)
	}
	if len(repoList.Items) == 0 && !force {
		return nil, &errSelectorNotReady{msg: fmt.Sprintf(
			"no GithubOrgRepository CRs found for %s/%s; "+
				"ensure the GithubOrgRepository controller has completed at least one scan, "+
				"or set %s=true to override",
			githubName, org, rulesetLabelForceRulesetTargets)}
	}

	// Wait until all CRs have a ScanState set. CreateOrUpdate fires a watch event
	// before Status().Update() runs, so CRs briefly exist with ScanState="". Acting
	// on a partial scan would write a spurious include list to GitHub (treating all
	// unscanned repos as Undetermined/fail-safe-included), which the drop-ratchet
	// then refuses to undo once the real facts arrive. We wait for the entire batch
	// to be scanned so the first write is based on complete information.
	var scannedCount, unscannedCount int
	for _, repo := range repoList.Items {
		if repo.Status.ScanState == "" {
			unscannedCount++
		} else {
			scannedCount++
		}
	}
	if scannedCount == 0 && !force {
		return nil, &errSelectorNotReady{msg: fmt.Sprintf(
			"no GithubOrgRepository CRs found for %s/%s; "+
				"ensure the GithubOrgRepository controller has completed at least one scan, "+
				"or set %s=true to override",
			githubName, org, rulesetLabelForceRulesetTargets)}
	}
	if unscannedCount > 0 && !force {
		return nil, &errSelectorNotReady{msg: fmt.Sprintf(
			"GithubOrgRepository CRs for %s/%s scan still in progress "+
				"(%d of %d unscanned); waiting for first complete scan",
			githubName, org, unscannedCount, len(repoList.Items))}
	}

	var scannedAt time.Time
	gathered := make([]gatheredRepo, 0, len(repoList.Items))
	for _, repo := range repoList.Items {
		if repo.Status.LastScanTime != nil && repo.Status.LastScanTime.Time.After(scannedAt) {
			scannedAt = repo.Status.LastScanTime.Time
		}
		if repo.Status.ScanState != v1.GithubOrgRepositoryScanStateReady {
			gathered = append(gathered, gatheredRepo{
				repo:         facts.RepoFacts{Name: repo.Spec.Name, Archived: repo.Status.Traits.Archived},
				undetermined: true,
			})
			continue
		}
		t := repo.Status.Traits
		gathered = append(gathered, gatheredRepo{repo: facts.RepoFacts{
			Name:             repo.Spec.Name,
			Archived:         t.Archived,
			IsCode:           t.IsCode,
			HasDepUpdater:    t.HasDepUpdater,
			SecretScanningOn: t.SecretScanningOn,
			GHASEnabled:      t.GHASEnabled,
			HyperspaceBot:    t.HyperspaceBot,
			CodeQLEnabled:    t.CodeQLEnabled,
		}})
	}

	// Empty-scan guard: a zero-repo result for a real org is suspicious (a PUT
	// would wipe the include list). Refuse unless forced.
	if len(gathered) == 0 && !force {
		return nil, fmt.Errorf("GithubOrgRepository list is empty; refusing to write (would empty the ruleset include list); set %s=true to override",
			rulesetLabelForceRulesetTargets)
	}

	_, currentList, err := currentIncludes(ctx, provider, rs.Status.RulesetID)
	if err != nil {
		return nil, fmt.Errorf("read current ruleset includes: %w", err)
	}

	targets, matched, undetermined := computeTargets(sel, gathered)

	// maxTargets guard: beyond this, a name-list is the wrong targeting tool.
	if len(targets) > maxTargets {
		return nil, fmt.Errorf("selector matched %d repositories, exceeding maxTargets (%d); reconsider the selector or raise maxTargets",
			len(targets), maxTargets)
	}

	// Drop-ratchet guard: refuse an over-large removal unless forced. Only
	// meaningful when there is a current set to shrink.
	if len(currentList) > 0 && !force {
		removed := removedCount(currentList, targets)
		if float64(removed)/float64(len(currentList))*100 > float64(dropPct) {
			return nil, fmt.Errorf("recompute would remove %d/%d repositories (> %d%% drop threshold); refusing without %s=true",
				removed, len(currentList), dropPct, rulesetLabelForceRulesetTargets)
		}
	}

	return &selectionResult{
		targets:      targets,
		matched:      matched,
		undetermined: undetermined,
		scannedAt:    scannedAt,
	}, nil
}

// succeedWithSelection stamps the selector observability counts onto status (in
// addition to the normal Ready bookkeeping) and then schedules the usual TTL
// requeue. When sel is nil it is equivalent to succeed() with no counts: the
// counts are applied inside succeed()'s conflict-retry closure, on the same
// re-fetched object it writes, so they survive the status update.
func (r *GithubOrganizationRulesetReconciler) succeedWithSelection(ctx context.Context, rs *v1.GithubOrganizationRuleset, sel *selectionResult) (reconcile.Result, error) {
	return r.succeed(ctx, rs, sel)
}
