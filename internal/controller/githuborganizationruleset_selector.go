// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	gogithub "github.com/google/go-github/v93/github"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
	"github.com/cloudoperators/repo-guard/internal/github"
	ghmetrics "github.com/cloudoperators/repo-guard/internal/metrics"
	"github.com/cloudoperators/repo-guard/internal/reposelect"
)

const (
	// rulesetLabelForceRepositorySelection bypasses the exclusion-growth ratchet.
	rulesetLabelForceRepositorySelection = "repo-guard.cloudoperators.dev/forceRepositorySelection"

	reasonWaitingForRepositoryFacts = "WaitingForRepositoryFacts"
	reasonExclusionGuardBlocked     = "ExclusionGuardBlocked"

	defaultMaxExclusions             = 1000
	defaultMaxExclusionGrowthPercent = 10

	factsWaitMinBackoff = 15 * time.Second
	factsWaitMaxBackoff = 5 * time.Minute
)

// selection is the result of evaluating a selector against an organization's facts.
type selection struct {
	repositories int
	matched      int
	undetermined int
	excluded     []string // fact-based exclusions, sorted
}

// toRepoFacts converts stored facts to the evaluator's input.
func toRepoFacts(cr *v1.GithubOrgRepository) facts.RepoFacts {
	f := cr.Status.Facts
	return facts.RepoFacts{
		Name:             cr.Spec.Name,
		Archived:         f.Archived,
		IsCode:           f.IsCode,
		HasDepUpdater:    f.HasDepUpdater,
		SecretScanningOn: f.SecretScanning,
		GHASEnabled:      f.GHASEnabled,
		CodeQLEnabled:    f.CodeQL,
		Custom:           f.Custom,
	}
}

// selectRepositories classifies every repository against the completed scan
// pass scanGeneration. Only repositories with authoritative facts (Ready, from
// that pass or later) that definitely do not match are excluded; undetermined,
// unscanned, stale, and probe-less repositories never are.
func selectRepositories(match v1.RepoCondition, repos []v1.GithubOrgRepository, scanGeneration int64) selection {
	probes := reposelect.Needs(match).Custom
	s := selection{repositories: len(repos)}
	for i := range repos {
		cr := &repos[i]
		// Facts older than the completed pass are a stale read (the scan and its
		// repositories are separate objects), so they are not authoritative.
		known := cr.Status.State == v1.GithubOrgRepositoryScanStateReady && cr.Status.ScanGeneration >= scanGeneration
		for _, p := range probes {
			if _, ok := cr.Status.Facts.Custom[p]; !ok {
				known = false // the probe was configured after this repo was scanned
			}
		}
		switch {
		case !known:
			s.undetermined++
		case reposelect.Matches(match, toRepoFacts(cr)):
			s.matched++
		default:
			s.excluded = append(s.excluded, cr.Spec.Name)
		}
	}
	slices.Sort(s.excluded)
	s.excluded = slices.Compact(s.excluded)
	return s
}

// checkExclusionGuards returns why a selection must not be applied, or "".
// previous is the last accepted fact-based exclusion list.
func checkExclusionGuards(sel *v1.RepositorySelector, previous []string, next selection, force bool) string {
	maxExcl := sel.MaxExclusions
	if maxExcl <= 0 {
		maxExcl = defaultMaxExclusions
	}
	if len(next.excluded) > maxExcl {
		return fmt.Sprintf("selection would exclude %d repositories, more than maxExclusions (%d); nothing was written",
			len(next.excluded), maxExcl)
	}
	if force || next.repositories == 0 {
		return ""
	}
	growth := defaultMaxExclusionGrowthPercent
	if sel.MaxExclusionGrowthPercent != nil {
		growth = *sel.MaxExclusionGrowthPercent
	}
	added := 0
	for _, name := range next.excluded {
		if _, found := slices.BinarySearch(previous, name); !found {
			added++
		}
	}
	if added*100 > growth*next.repositories {
		return fmt.Sprintf("selection would newly exclude %d of %d repositories (%.1f%%), more than maxExclusionGrowthPercent (%d%%); "+
			"nothing was written. Review status.repositorySelection and set the label %s: \"true\" to apply it",
			added, next.repositories, float64(added*100)/float64(next.repositories), growth, rulesetLabelForceRepositorySelection)
	}
	return ""
}

// selectorDesiredSpec returns the spec to write: include ["~ALL"], exclude =
// spec patterns + selector exclusions + fact-based exclusions.
func selectorDesiredSpec(spec v1.GithubOrganizationRulesetSpec, excluded []string) v1.GithubOrganizationRulesetSpec {
	out := *spec.DeepCopy()
	if out.Conditions == nil {
		out.Conditions = &v1.RulesetConditions{}
	}
	var patterns []string
	var protected *bool
	if rn := out.Conditions.RepositoryName; rn != nil {
		patterns, protected = rn.Exclude, rn.Protected
	}
	exclude := slices.Concat(patterns, out.RepositorySelector.Exclude, excluded)
	slices.Sort(exclude)
	out.Conditions.RepositoryName = &v1.RulesetRepositoryNameCondition{
		Include:   []string{"~ALL"},
		Exclude:   slices.Compact(exclude),
		Protected: protected,
	}
	return out
}

// payloadHash identifies a ruleset payload.
func payloadHash(rs gogithub.RepositoryRuleset) string {
	raw, _ := json.Marshal(rs) // a plain struct; cannot fail
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

// getScan returns the repository scan of the ruleset's organization, or nil.
func (r *GithubOrganizationRulesetReconciler) getScan(ctx context.Context, rs *v1.GithubOrganizationRuleset) (*v1.GithubOrgRepositoryScan, error) {
	scan := &v1.GithubOrgRepositoryScan{}
	key := types.NamespacedName{Namespace: rs.Namespace, Name: RepositoryScanName(rs.Spec.Github, rs.Spec.Organization)}
	if err := r.Get(ctx, key, scan); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return scan, nil
}

// selectorFactsAdvanced reports whether a selector ruleset must be re-evaluated
// because a newer completed scan is available (or its scan disappeared). It is
// used to keep the completedTTL short-circuit from hiding fact changes.
func (r *GithubOrganizationRulesetReconciler) selectorFactsAdvanced(ctx context.Context, rs *v1.GithubOrganizationRuleset) bool {
	if rs.Spec.RepositorySelector == nil {
		return false
	}
	scan, err := r.getScan(ctx, rs)
	if err != nil || scan == nil {
		return true
	}
	prev := rs.Status.RepositorySelection
	return prev == nil || prev.ScanGeneration != scan.Status.ScanGeneration
}

// reconcileSelector evaluates spec.repositorySelector against the stored
// repository facts and writes the resulting ruleset when it changed.
//
// The selection is recomputed only when its inputs change: a newer completed
// scan pass, a new ruleset generation, or the force label on a blocked
// selection. Everything else (status writes, label edits, TTL wake-ups) reuses
// the last accepted selection, and the ruleset is written only when its payload
// changed or completedTTL asks for drift correction.
func (r *GithubOrganizationRulesetReconciler) reconcileSelector(ctx context.Context, rs *v1.GithubOrganizationRuleset, provider github.RulesetProvider) (reconcile.Result, error) {
	l := log.FromContext(ctx)
	sel := rs.Spec.RepositorySelector

	scan, err := r.getScan(ctx, rs)
	if err != nil {
		return reconcile.Result{}, err
	}
	if scan == nil {
		return r.waitForFacts(ctx, rs, "no repository scan exists for this organization yet; "+
			"the repository fact scanner must be enabled and map this Github to a scanner Github")
	}
	if scan.Status.ScanGeneration == 0 {
		msg := fmt.Sprintf("waiting for the first repository scan pass to complete (%d of %d repositories pending)",
			scan.Status.PendingRepositories, scan.Status.Repositories)
		if scan.Status.Error != "" {
			msg += ": " + scan.Status.Error
		}
		return r.waitForFacts(ctx, rs, msg)
	}
	if r.FactsConfig != nil {
		if verr := reposelect.Validate(sel.Match, *r.FactsConfig); verr != nil {
			return r.fail(ctx, rs, "invalid repositorySelector: "+verr.Error())
		}
	}

	prev := rs.Status.RepositorySelection
	force := rs.Labels[rulesetLabelForceRepositorySelection] == rulesetLabelEnabled
	recompute := prev == nil ||
		prev.ScanGeneration != scan.Status.ScanGeneration ||
		prev.ObservedGeneration != rs.Generation ||
		(prev.Blocked != "" && force)
	if !recompute && prev.Blocked != "" {
		// Still blocked on the same inputs; wait for a new scan, spec, or the force
		// label. Republish the gauges: after a restart nothing else sets them.
		ghmetrics.SetGithubOrganizationRulesetMetrics(rs)
		ghmetrics.SetRulesetSelectionMetrics(rs)
		return reconcile.Result{}, nil
	}

	next := &v1.RulesetRepositorySelectionStatus{}
	if prev != nil {
		next = prev.DeepCopy()
	}
	if recompute {
		// Read the repositories past the cache: the scan writes them before it
		// records the completed pass, so an uncached list read after seeing that
		// pass holds its facts. selectRepositories still ignores stale facts.
		var repos v1.GithubOrgRepositoryList
		reader := client.Reader(r.Client)
		if r.APIReader != nil {
			reader = r.APIReader
		}
		if err := reader.List(ctx, &repos, client.InNamespace(rs.Namespace),
			client.MatchingLabels{repoScanLabelScanUID: string(scan.UID)}); err != nil {
			return reconcile.Result{}, err
		}
		s := selectRepositories(sel.Match, repos.Items, scan.Status.ScanGeneration)
		next.ScanGeneration = scan.Status.ScanGeneration
		next.ObservedGeneration = rs.Generation
		next.Repositories, next.Matched, next.Undetermined = s.repositories, s.matched, s.undetermined
		next.LastEvaluationTime = &metav1.Time{Time: time.Now()}
		var previous []string
		if prev != nil {
			previous = prev.ExcludedRepositories
		}
		if blocked := checkExclusionGuards(sel, previous, s, force); blocked != "" {
			next.Blocked = blocked
			l.Info("repository selection refused by guard", "reason", blocked)
			return r.blockSelection(ctx, rs, next)
		}
		next.Blocked = ""
		next.ExcludedRepositories = s.excluded
		l.Info("computed repository selection", "scanGeneration", next.ScanGeneration,
			"repositories", s.repositories, "matched", s.matched, "excluded", len(s.excluded), "undetermined", s.undetermined)
	}

	desired := github.SpecToGitHub(selectorDesiredSpec(rs.Spec, next.ExcludedRepositories))
	hash := payloadHash(desired)
	excludedMsg := fmt.Sprintf("%d of %d repositories excluded by facts, %d undetermined", len(next.ExcludedRepositories), next.Repositories, next.Undetermined)

	if rs.Labels[rulesetLabelDryRun] == rulesetLabelEnabled {
		l.Info("dry-run mode: skipping GitHub ruleset mutations", "name", rs.Spec.Name, "excluded", len(next.ExcludedRepositories))
		return r.succeedSelector(ctx, rs, next, "DryRun", "dry run: "+excludedMsg, recompute)
	}
	if rs.Labels[rulesetLabelAddRuleset] == rulesetLabelDisabled {
		l.Info("addRuleset=false: skipping GitHub ruleset create/update", "name", rs.Spec.Name)
		return r.succeedSelector(ctx, rs, next, "Synced", "addRuleset=false: "+excludedMsg, recompute)
	}

	// A ruleset that is not Ready may have failed its last write (fail() stamps
	// lastSyncTime), so the hash and TTL alone would skip the retry.
	write := rs.Status.RulesetID == nil || hash != next.AppliedHash || completedTTLExpired(rs) ||
		rs.Status.State != v1.GithubOrganizationRulesetStateReady
	if write {
		// The cache can lag behind our own status write, so a stale object would
		// re-send a payload that was just applied. Confirm against the API server
		// before calling GitHub; writes are rare, so the extra GET is cheap.
		if applied, ferr := r.alreadyApplied(ctx, rs, hash); ferr != nil || applied {
			if applied {
				l.V(1).Info("ruleset already applied; cache is stale, not writing", "name", rs.Spec.Name)
			}
			return reconcile.Result{}, ferr
		}
		if stop, res, werr := r.writeRuleset(ctx, rs, provider, desired); stop {
			return res, werr
		}
		next.AppliedHash = hash
	} else {
		l.V(1).Info("ruleset unchanged; not writing", "name", rs.Spec.Name)
	}
	// Stamp lastSyncTime only for a write: it is the completedTTL clock, and a
	// recompute that changes nothing must not postpone drift correction.
	return r.succeedSelector(ctx, rs, next, "Synced", "ruleset synced: "+excludedMsg, write)
}

// completedTTLExpired reports whether the completedTTL label asks for a
// drift-correcting write.
func completedTTLExpired(rs *v1.GithubOrganizationRuleset) bool {
	ttl, err := time.ParseDuration(rs.Labels[rulesetLabelCompletedTTL])
	return err == nil && ttl > 0 && rs.Status.LastSyncTime != nil && time.Since(rs.Status.LastSyncTime.Time) >= ttl
}

// alreadyApplied re-reads the ruleset, bypassing the cache, and reports whether
// the payload with this hash is already on GitHub for the current spec. The
// status write that recorded it emits an event, so the next reconcile sees it.
func (r *GithubOrganizationRulesetReconciler) alreadyApplied(ctx context.Context, rs *v1.GithubOrganizationRuleset, hash string) (bool, error) {
	if r.APIReader == nil {
		return false, nil
	}
	fresh := &v1.GithubOrganizationRuleset{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(rs), fresh); err != nil {
		return false, err
	}
	sel := fresh.Status.RepositorySelection
	return fresh.Generation == rs.Generation && fresh.Status.RulesetID != nil &&
		fresh.Status.State == v1.GithubOrganizationRulesetStateReady &&
		sel != nil && sel.AppliedHash == hash && !completedTTLExpired(fresh), nil
}

// waitForFacts reports Ready=False/WaitingForRepositoryFacts and backs off.
// The repository scan watch wakes the ruleset as soon as a pass completes;
// the backoff is a safety net.
func (r *GithubOrganizationRulesetReconciler) waitForFacts(ctx context.Context, rs *v1.GithubOrganizationRuleset, msg string) (reconcile.Result, error) {
	since := time.Now()
	for _, c := range rs.Status.Conditions {
		if c.Type == "Ready" && c.Reason == reasonWaitingForRepositoryFacts {
			since = c.LastTransitionTime.Time
		}
	}
	backoff := min(max(time.Since(since), factsWaitMinBackoff), factsWaitMaxBackoff)
	log.FromContext(ctx).Info("waiting for repository facts", "name", rs.Spec.Name, "reason", msg, "retryIn", backoff)
	err := r.updateStatusIfChanged(ctx, rs, func(s *v1.GithubOrganizationRulesetStatus) {
		s.State = v1.GithubOrganizationRulesetStatePending
		s.Message = msg
		setStatusCondition(s, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: reasonWaitingForRepositoryFacts, Message: msg})
	})
	return reconcile.Result{RequeueAfter: backoff}, err
}

// blockSelection records a guard refusal. The GitHub ruleset is left as is.
func (r *GithubOrganizationRulesetReconciler) blockSelection(ctx context.Context, rs *v1.GithubOrganizationRuleset, next *v1.RulesetRepositorySelectionStatus) (reconcile.Result, error) {
	err := r.updateStatusIfChanged(ctx, rs, func(s *v1.GithubOrganizationRulesetStatus) {
		s.State = v1.GithubOrganizationRulesetStateFailed
		s.Message = next.Blocked
		s.RepositorySelection = next
		setStatusCondition(s, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: reasonExclusionGuardBlocked, Message: next.Blocked})
	})
	if err == nil {
		ghmetrics.IncRulesetSyncFailure(rs.Spec.Github, rs.Spec.Organization, rs.Spec.Name)
	}
	return reconcile.Result{}, err
}

// succeedSelector marks a selector ruleset Ready. It writes status only when
// something changed, so its own status writes do not cause a write loop.
// stamp refreshes lastSyncTime (the completedTTL clock); pass true after a
// recompute or a GitHub write.
func (r *GithubOrganizationRulesetReconciler) succeedSelector(ctx context.Context, rs *v1.GithubOrganizationRuleset, next *v1.RulesetRepositorySelectionStatus, reason, msg string, stamp bool) (reconcile.Result, error) {
	generation := rs.Generation
	err := r.updateStatusIfChanged(ctx, rs, func(s *v1.GithubOrganizationRulesetStatus) {
		if stamp || s.LastSyncTime == nil {
			s.LastSyncTime = &metav1.Time{Time: time.Now()}
		}
		s.State = v1.GithubOrganizationRulesetStateReady
		s.Message = msg
		s.ObservedGeneration = generation
		s.RepositorySelection = next
		setStatusCondition(s, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: reason, Message: msg})
	})
	if err != nil {
		return reconcile.Result{}, err
	}
	if d := rulesetTTLRequeue(rs); d > 0 {
		return reconcile.Result{RequeueAfter: d}, nil
	}
	return reconcile.Result{}, nil
}

// updateStatusIfChanged applies mutate to the latest status and writes it
// only when it differs, then refreshes rs and the selection metrics.
func (r *GithubOrganizationRulesetReconciler) updateStatusIfChanged(ctx context.Context, rs *v1.GithubOrganizationRuleset, mutate func(*v1.GithubOrganizationRulesetStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &v1.GithubOrganizationRuleset{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(rs), latest); err != nil {
			return err
		}
		before := latest.Status.DeepCopy()
		mutate(&latest.Status)
		if !equality.Semantic.DeepEqual(*before, latest.Status) {
			if err := r.Client.Status().Update(ctx, latest); err != nil {
				return err
			}
		}
		rs.Status = latest.Status
		ghmetrics.SetGithubOrganizationRulesetMetrics(latest)
		ghmetrics.SetRulesetSelectionMetrics(latest)
		return nil
	})
}

// setStatusCondition upserts a condition, keeping LastTransitionTime while the
// status value is unchanged.
func setStatusCondition(s *v1.GithubOrganizationRulesetStatus, cond metav1.Condition) {
	rs := &v1.GithubOrganizationRuleset{Status: *s}
	cond.LastTransitionTime = metav1.Now()
	for _, c := range s.Conditions {
		if c.Type == cond.Type && c.Status == cond.Status && c.Reason == cond.Reason && c.Message == cond.Message {
			return // identical: keep it byte-for-byte so the status compares equal
		}
	}
	setRulesetCondition(rs, cond)
	s.Conditions = rs.Status.Conditions
}

// rulesetsForScan maps a repository scan to the selector rulesets of its organization.
func (r *GithubOrganizationRulesetReconciler) rulesetsForScan(ctx context.Context, o client.Object) []reconcile.Request {
	var list v1.GithubOrganizationRulesetList
	if err := r.List(ctx, &list, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, rs := range list.Items {
		if rs.Spec.RepositorySelector != nil && RepositoryScanName(rs.Spec.Github, rs.Spec.Organization) == o.GetName() {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&rs)})
		}
	}
	return reqs
}

// scanCompletedPredicate passes scan creations, deletions, and completed passes,
// not the per-chunk progress updates.
var scanCompletedPredicate = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldScan, ok1 := e.ObjectOld.(*v1.GithubOrgRepositoryScan)
		newScan, ok2 := e.ObjectNew.(*v1.GithubOrgRepositoryScan)
		return !ok1 || !ok2 || oldScan.Status.ScanGeneration != newScan.Status.ScanGeneration ||
			oldScan.Status.Error != newScan.Status.Error
	},
}
