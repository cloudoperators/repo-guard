// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-github/v93/github"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
	ghmetrics "github.com/cloudoperators/repo-guard/internal/metrics"
)

const (
	// repoScanLabelScanUID ties a GithubOrgRepository to its GithubOrgRepositoryScan.
	repoScanLabelScanUID = "repo-guard.cloudoperators.dev/repository-scan-uid"
	// repoScanLabelManaged marks GithubOrgRepositoryScans created by the sync controller.
	repoScanLabelManaged = "repo-guard.cloudoperators.dev/managed-by"
	repoScanManagedValue = "repository-scanner"

	repoScanSyncKey = "repository-scan-sync"

	defaultRepoScanChunkSize  = 50
	defaultRepoScanInterval   = 6 * time.Hour
	defaultRepoScanChunkDelay = 2 * time.Second
	repoScanNotReadyRetry     = 30 * time.Second
)

// RepoScannerOptions configures the repository fact scanner.
type RepoScannerOptions struct {
	// ScannerGithubs maps the main Github CR (as referenced by
	// GithubOrganizationRuleset.spec.github) to the read-only Github CR used
	// for scanning. Organizations of an unmapped Github are never scanned.
	ScannerGithubs map[string]string
	// ChunkSize is the number of repositories scanned per reconcile.
	ChunkSize int
	// Interval is the time between the completion of one full pass and the start of the next.
	Interval time.Duration
	// ChunkDelay is the pause between chunks of a pass.
	ChunkDelay time.Duration
	// Facts configures fact gathering (non-code languages, custom probes).
	Facts facts.Config
}

func (o RepoScannerOptions) withDefaults() RepoScannerOptions {
	if o.ChunkSize <= 0 {
		o.ChunkSize = defaultRepoScanChunkSize
	}
	if o.Interval <= 0 {
		o.Interval = defaultRepoScanInterval
	}
	if o.ChunkDelay <= 0 {
		o.ChunkDelay = defaultRepoScanChunkDelay
	}
	return o
}

// dnsName builds a valid DNS-1123 subdomain from human-readable parts plus a
// hash of the exact identity, so distinct identities never collide even when
// their sanitized parts do (case, '_', '.', truncation).
func dnsName(identity string, parts ...string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.Join(parts, "--")) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	const maxPrefix = 200 // leaves room for the suffix within the 253-char limit
	prefix := strings.Trim(b.String(), "-")
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	sum := sha256.Sum256([]byte(identity))
	suffix := hex.EncodeToString(sum[:])[:10]
	if prefix == "" {
		return suffix
	}
	return prefix + "-" + suffix
}

// RepositoryScanName is the name of the GithubOrgRepositoryScan for an organization.
func RepositoryScanName(githubName, org string) string {
	return dnsName(githubName+"\x00"+org, githubName, org)
}

// orgRepositoryName is the name of the GithubOrgRepository of one repository.
// The hash covers the immutable repository id, so the CR survives renames.
func orgRepositoryName(githubName, org, repo string, id int64) string {
	return dnsName(githubName+"\x00"+org+"\x00"+strconv.FormatInt(id, 10), githubName, org, repo)
}

// rateLimitReset reports whether err is a GitHub rate limit and when to retry.
func rateLimitReset(err error) (time.Time, bool) {
	if e, ok := errors.AsType[*github.RateLimitError](err); ok {
		return e.Rate.Reset.Time, true
	}
	if e, ok := errors.AsType[*github.AbuseRateLimitError](err); ok {
		d := e.GetRetryAfter()
		if d <= 0 {
			d = time.Minute
		}
		return time.Now().Add(d), true
	}
	if err != nil {
		return parseGitHubRateLimitReset(err.Error())
	}
	return time.Time{}, false
}

// ---------------------------------------------------------------------------
// Sync: GithubOrganizationRuleset (with repositorySelector) -> GithubOrgRepositoryScan
// ---------------------------------------------------------------------------

// GithubOrgRepositoryScanSyncReconciler keeps exactly one GithubOrgRepositoryScan
// per (github, organization) referenced by a GithubOrganizationRuleset with a
// repositorySelector in the same namespace. It never calls GitHub.
type GithubOrgRepositoryScanSyncReconciler struct {
	client.Client
}

// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborganizationrulesets,verbs=get;list;watch
// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborgrepositoryscans,verbs=get;list;watch;create;delete

func (r *GithubOrgRepositoryScanSyncReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, err error) {
	done := ghmetrics.StartReconcileTimer("GithubOrgRepositoryScanSync")
	defer func() { done(reconcileResult(res, err)) }()
	l := log.FromContext(ctx)
	ns := req.Namespace

	var rulesets v1.GithubOrganizationRulesetList
	if err := r.List(ctx, &rulesets, client.InNamespace(ns)); err != nil {
		return ctrl.Result{}, err
	}
	want := map[string]v1.GithubOrgRepositoryScanSpec{}
	for _, rs := range rulesets.Items {
		if rs.Spec.RepositorySelector == nil || !rs.DeletionTimestamp.IsZero() {
			continue
		}
		want[RepositoryScanName(rs.Spec.Github, rs.Spec.Organization)] = v1.GithubOrgRepositoryScanSpec{
			Github: rs.Spec.Github, Organization: rs.Spec.Organization,
		}
	}

	var scans v1.GithubOrgRepositoryScanList
	if err := r.List(ctx, &scans, client.InNamespace(ns), client.MatchingLabels{repoScanLabelManaged: repoScanManagedValue}); err != nil {
		return ctrl.Result{}, err
	}
	have := map[string]bool{}
	for i := range scans.Items {
		s := &scans.Items[i]
		have[s.Name] = true
		if _, ok := want[s.Name]; ok || !s.DeletionTimestamp.IsZero() {
			continue
		}
		l.Info("no selector ruleset references organization anymore; deleting its repository scan", "scan", s.Name)
		if err := r.Delete(ctx, s, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if have[name] {
			continue
		}
		scan := &v1.GithubOrgRepositoryScan{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: ns,
				Labels: map[string]string{repoScanLabelManaged: repoScanManagedValue},
			},
			Spec: want[name],
		}
		l.Info("creating repository scan", "scan", name, "github", scan.Spec.Github, "organization", scan.Spec.Organization)
		if err := r.Create(ctx, scan); client.IgnoreAlreadyExists(err) != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *GithubOrgRepositoryScanSyncReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toNamespace := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: repoScanSyncKey}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("githuborgrepositoryscan-sync").
		Watches(&v1.GithubOrganizationRuleset{}, toNamespace).
		Watches(&v1.GithubOrgRepositoryScan{}, toNamespace, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// ---------------------------------------------------------------------------
// Scan: GithubOrgRepositoryScan -> GithubOrgRepository facts
// ---------------------------------------------------------------------------

// GithubOrgRepositoryScanReconciler scans the repositories of one organization
// in chunks with the read-only scanner App and records their facts on
// GithubOrgRepository CRs.
//
// A pass starts by listing the organization's repositories and upserting one
// GithubOrgRepository per repository (pruning those that disappeared). Each
// following reconcile scans up to ChunkSize repositories whose
// status.scanGeneration is behind the pass; progress is therefore persisted on
// the repository CRs themselves. When no repository is pending the pass is
// complete and status.scanGeneration advances. A rate limit stops the chunk
// immediately, leaves the affected repository untouched (previous facts kept),
// and requeues at the reset time.
type GithubOrgRepositoryScanReconciler struct {
	client.Client
	Options                 RepoScannerOptions
	MaxConcurrentReconciles int
	// APIReader reads bypassing the cache. A pass is closed only once the API
	// server, not the cache, shows no pending repository. Optional; without it
	// the cache is trusted.
	APIReader client.Reader

	// metricLabels maps a scan's NamespacedName to its {github, organization}
	// metric labels (the namespace label is the key's namespace). Scans have no finalizer, so a deleted scan is only seen as
	// NotFound; this is how its metrics are still found and removed.
	metricLabels sync.Map
}

// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborgrepositoryscans,verbs=get;list;watch
// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborgrepositoryscans/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborgrepositories,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborgrepositories/status,verbs=get;update;patch

func (r *GithubOrgRepositoryScanReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, err error) {
	done := ghmetrics.StartReconcileTimer("GithubOrgRepositoryScan")
	defer func() { done(reconcileResult(res, err)) }()
	opts := r.Options.withDefaults()

	scan := &v1.GithubOrgRepositoryScan{}
	if err := r.Get(ctx, req.NamespacedName, scan); err != nil {
		if apierrors.IsNotFound(err) {
			r.deleteScanMetrics(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	gh, org := scan.Spec.Github, scan.Spec.Organization
	if !scan.DeletionTimestamp.IsZero() {
		r.deleteScanMetrics(req.NamespacedName)
		ghmetrics.DeleteRepositoryScanMetrics(scan.Namespace, gh, org)
		return ctrl.Result{}, nil
	}
	r.metricLabels.Store(req.NamespacedName, [2]string{gh, org})
	l := log.FromContext(ctx).WithValues("github", gh, "organization", org)
	base := scan.DeepCopy()
	defer func() {
		ghmetrics.SetRepositoryScanMetrics(scan)
		if err == nil {
			err = r.patchStatus(ctx, base, scan)
		}
	}()

	now := time.Now()
	if until := scan.Status.RateLimitedUntil; until != nil {
		if now.Before(until.Time) {
			return ctrl.Result{RequeueAfter: until.Sub(now) + time.Second}, nil
		}
		scan.Status.RateLimitedUntil = nil
	}

	// Pass scheduling: idle until the interval since the last completion elapsed.
	idle := scan.Status.CurrentGeneration == scan.Status.ScanGeneration
	if idle && scan.Status.LastCompletedTime != nil {
		if next := scan.Status.LastCompletedTime.Add(opts.Interval); now.Before(next) {
			return ctrl.Result{RequeueAfter: next.Sub(now)}, nil
		}
	}

	// Resolve the read-only scanner App. No mapping => never call GitHub.
	scannerName, ok := opts.ScannerGithubs[gh]
	if !ok {
		scan.Status.Error = fmt.Sprintf("no scanner Github CR is mapped to Github %q; configure the repository scanner mapping", gh)
		return ctrl.Result{}, nil
	}
	cc := GithubClients[scannerName]
	if cc == nil {
		scan.Status.Error = fmt.Sprintf("scanner Github CR %q is not ready", scannerName)
		return ctrl.Result{RequeueAfter: repoScanNotReadyRetry}, nil
	}
	if scan.Status.ScannerGithub != scannerName || scan.Status.InstallationID == 0 {
		app, err := cc.NewAppClient()
		if err != nil {
			scan.Status.Error = fmt.Sprintf("scanner app client: %v", err)
			return ctrl.Result{RequeueAfter: repoScanNotReadyRetry}, nil
		}
		inst, _, err := app.Apps.GetOrganizationInstallation(ctx, org)
		if err != nil {
			return r.stopOnError(scan, l, "find scanner installation", err, opts.Interval), nil
		}
		scan.Status.ScannerGithub, scan.Status.InstallationID = scannerName, inst.GetID()
	}
	ghc, err := cc.NewInstallationClient(scan.Status.InstallationID)
	if err != nil {
		scan.Status.Error = fmt.Sprintf("scanner installation client: %v", err)
		return ctrl.Result{RequeueAfter: repoScanNotReadyRetry}, nil
	}
	gatherer := facts.NewGatherer(ghc, org, opts.Facts)

	if idle {
		return r.startPass(ctx, scan, gatherer, l)
	}
	return r.scanChunk(ctx, scan, ghc, gatherer, opts, l)
}

// stopOnError records err on the scan and decides when to retry: at the reset
// time for a rate limit, otherwise after retry.
func (r *GithubOrgRepositoryScanReconciler) stopOnError(scan *v1.GithubOrgRepositoryScan, l logr.Logger, what string, err error, retry time.Duration) ctrl.Result {
	if reset, ok := rateLimitReset(err); ok {
		wait := max(time.Until(reset), 0)
		ghmetrics.ObserveRateLimitHit("GithubOrgRepositoryScan", "api", wait)
		scan.Status.RateLimitedUntil = &metav1.Time{Time: reset}
		l.Info("rate limited; pausing repository scan", "what", what, "until", reset)
		return ctrl.Result{RequeueAfter: wait + time.Second}
	}
	scan.Status.Error = fmt.Sprintf("%s: %v", what, err)
	return ctrl.Result{RequeueAfter: retry}
}

// ownedRepositories lists the GithubOrgRepositories of a scan.
func (r *GithubOrgRepositoryScanReconciler) ownedRepositories(ctx context.Context, scan *v1.GithubOrgRepositoryScan) ([]v1.GithubOrgRepository, error) {
	var list v1.GithubOrgRepositoryList
	if err := r.List(ctx, &list, client.InNamespace(scan.Namespace), client.MatchingLabels{repoScanLabelScanUID: string(scan.UID)}); err != nil {
		return nil, err
	}
	return list.Items, nil
}

type passCounts struct{ total, pending, undetermined int }

// serverPassCounts counts the scan's repositories for pass gen, reading past
// the cache when an APIReader is set.
func (r *GithubOrgRepositoryScanReconciler) serverPassCounts(ctx context.Context, scan *v1.GithubOrgRepositoryScan, gen int64) (passCounts, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	var list v1.GithubOrgRepositoryList
	if err := reader.List(ctx, &list, client.InNamespace(scan.Namespace),
		client.MatchingLabels{repoScanLabelScanUID: string(scan.UID)}); err != nil {
		return passCounts{}, err
	}
	c := passCounts{total: len(list.Items)}
	for _, cr := range list.Items {
		if cr.Status.ScanGeneration < gen {
			c.pending++
		}
		if cr.Status.State == v1.GithubOrgRepositoryScanStateUndetermined {
			c.undetermined++
		}
	}
	return c, nil
}

// startPass lists the organization's repositories, upserts their CRs, prunes
// vanished ones, and opens a new pass.
func (r *GithubOrgRepositoryScanReconciler) startPass(ctx context.Context, scan *v1.GithubOrgRepositoryScan, g *facts.Gatherer, l logr.Logger) (ctrl.Result, error) {
	repos, err := g.ListRepos(ctx)
	if err != nil {
		if _, limited := rateLimitReset(err); !limited {
			// The App may have been uninstalled or reinstalled: resolve the
			// installation again on the next attempt.
			scan.Status.InstallationID = 0
		}
		return r.stopOnError(scan, l, "list repositories", err, repoScanNotReadyRetry), nil
	}
	existing, err := r.ownedRepositories(ctx, scan)
	if err != nil {
		return ctrl.Result{}, err
	}
	byID := make(map[int64]*v1.GithubOrgRepository, len(existing))
	for i := range existing {
		byID[existing[i].Spec.RepositoryID] = &existing[i]
	}

	listed := make(map[int64]bool, len(repos))
	for _, repo := range repos {
		id := repo.GetID()
		if id == 0 || listed[id] {
			continue
		}
		listed[id] = true
		if cr, ok := byID[id]; ok {
			if cr.Spec.Name != repo.GetName() {
				cr.Spec.Name = repo.GetName()
				if err := r.Update(ctx, cr); err != nil {
					return ctrl.Result{}, err
				}
			}
			continue
		}
		if err := r.createRepository(ctx, scan, repo.GetName(), id); err != nil {
			return ctrl.Result{}, err
		}
	}
	for id, cr := range byID {
		if !listed[id] {
			l.Info("repository no longer exists; deleting its facts", "repository", cr.Spec.Name)
			if err := r.Delete(ctx, cr); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
	}

	scan.Status.CurrentGeneration = scan.Status.ScanGeneration + 1
	scan.Status.Repositories = len(listed)
	scan.Status.PendingRepositories = len(listed)
	scan.Status.PassStartTime = &metav1.Time{Time: time.Now()}
	scan.Status.Error = ""
	l.Info("started repository scan pass", "generation", scan.Status.CurrentGeneration, "repositories", len(listed))
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// deleteScanMetrics removes the metrics of a scan that no longer exists.
func (r *GithubOrgRepositoryScanReconciler) deleteScanMetrics(key types.NamespacedName) {
	if v, ok := r.metricLabels.LoadAndDelete(key); ok {
		labels := v.([2]string)
		ghmetrics.DeleteRepositoryScanMetrics(key.Namespace, labels[0], labels[1])
	}
}

func (r *GithubOrgRepositoryScanReconciler) createRepository(ctx context.Context, scan *v1.GithubOrgRepositoryScan, name string, id int64) error {
	cr := &v1.GithubOrgRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      orgRepositoryName(scan.Spec.Github, scan.Spec.Organization, name, id),
			Namespace: scan.Namespace,
			Labels:    map[string]string{repoScanLabelScanUID: string(scan.UID)},
		},
		Spec: v1.GithubOrgRepositorySpec{Github: scan.Spec.Github, Organization: scan.Spec.Organization, Name: name, RepositoryID: id},
	}
	if err := ctrl.SetControllerReference(scan, cr, r.Scheme()); err != nil {
		return err
	}
	if err := r.Create(ctx, cr); err != nil {
		return client.IgnoreAlreadyExists(err)
	}
	cr.Status.State = v1.GithubOrgRepositoryScanStatePending
	return r.Status().Update(ctx, cr)
}

// scanChunk scans up to ChunkSize pending repositories of the current pass.
func (r *GithubOrgRepositoryScanReconciler) scanChunk(ctx context.Context, scan *v1.GithubOrgRepositoryScan, gc *github.Client, g *facts.Gatherer, opts RepoScannerOptions, l logr.Logger) (ctrl.Result, error) {
	gen := scan.Status.CurrentGeneration
	repos, err := r.ownedRepositories(ctx, scan)
	if err != nil {
		return ctrl.Result{}, err
	}
	slices.SortFunc(repos, func(a, b v1.GithubOrgRepository) int { return strings.Compare(a.Name, b.Name) })
	var pending []*v1.GithubOrgRepository
	for i := range repos {
		if repos[i].Status.ScanGeneration < gen {
			pending = append(pending, &repos[i])
		}
	}
	need := facts.NeedAll(opts.Facts)

	scanned, deleted := 0, map[string]bool{}
	var result ctrl.Result
chunk:
	for _, cr := range pending[:min(opts.ChunkSize, len(pending))] {
		repo, _, err := gc.Repositories.GetByID(ctx, cr.Spec.RepositoryID)
		var f facts.RepoFacts
		switch {
		case facts.IsNotFound(err):
			l.Info("repository disappeared during the pass; deleting its facts", "repository", cr.Spec.Name)
			if err := r.Delete(ctx, cr); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			deleted[cr.Name] = true
			continue
		case err == nil:
			f, err = g.GatherFacts(ctx, repo, need)
		}
		if _, limited := rateLimitReset(err); limited {
			// Leave this repository untouched: its previous facts stay valid.
			result = r.stopOnError(scan, l, "scan "+cr.Spec.Name, err, repoScanNotReadyRetry)
			break chunk
		}
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		if repo != nil && repo.GetName() != "" && repo.GetName() != cr.Spec.Name {
			cr.Spec.Name = repo.GetName()
			if err := r.Update(ctx, cr); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.recordFacts(ctx, cr, gen, f, err); err != nil {
			return ctrl.Result{}, err
		}
		scanned++
	}

	// pending points into repos, so repos reflects what this chunk wrote.
	undetermined := 0
	for i := range repos {
		if !deleted[repos[i].Name] && repos[i].Status.State == v1.GithubOrgRepositoryScanStateUndetermined {
			undetermined++
		}
	}
	scan.Status.Repositories = len(repos) - len(deleted)
	scan.Status.PendingRepositories = len(pending) - scanned - len(deleted)
	scan.Status.UndeterminedRepositories = undetermined
	if scan.Status.RateLimitedUntil != nil {
		return result, nil
	}
	if scan.Status.PendingRepositories > 0 {
		return ctrl.Result{RequeueAfter: opts.ChunkDelay}, nil
	}
	// The cache may lack CRs created at pass start or still hold deleted ones,
	// so its "nothing pending" is not proof. Confirm, and take the final counts,
	// from the API server before closing the pass.
	counts, err := r.serverPassCounts(ctx, scan, gen)
	if err != nil {
		return ctrl.Result{}, err
	}
	scan.Status.Repositories, scan.Status.PendingRepositories, scan.Status.UndeterminedRepositories = counts.total, counts.pending, counts.undetermined
	undetermined = counts.undetermined
	if counts.pending > 0 {
		l.V(1).Info("cache is behind; repositories still pending on the API server", "pending", counts.pending)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	scan.Status.ScanGeneration = gen
	scan.Status.LastCompletedTime = &metav1.Time{Time: time.Now()}
	scan.Status.Error = ""
	l.Info("completed repository scan pass", "generation", gen, "repositories", scan.Status.Repositories, "undetermined", undetermined)
	return ctrl.Result{RequeueAfter: opts.Interval}, nil
}

// recordFacts writes the result of one repository scan. On a gather error the
// previous facts are kept and the repository is marked Undetermined.
func (r *GithubOrgRepositoryScanReconciler) recordFacts(ctx context.Context, cr *v1.GithubOrgRepository, gen int64, f facts.RepoFacts, gatherErr error) error {
	base := cr.DeepCopy()
	cr.Status.ScanGeneration = gen
	cr.Status.LastScanTime = &metav1.Time{Time: time.Now()}
	if gatherErr != nil {
		cr.Status.State = v1.GithubOrgRepositoryScanStateUndetermined
		cr.Status.LastError = gatherErr.Error()
	} else {
		cr.Status.State = v1.GithubOrgRepositoryScanStateReady
		cr.Status.LastError = ""
		cr.Status.Facts = v1.GithubOrgRepositoryFacts{
			IsCode:         f.IsCode,
			Archived:       f.Archived,
			HasDepUpdater:  f.HasDepUpdater,
			SecretScanning: f.SecretScanningOn,
			GHASEnabled:    f.GHASEnabled,
			CodeQL:         f.CodeQLEnabled,
			Custom:         f.Custom,
		}
	}
	return client.IgnoreNotFound(r.Status().Patch(ctx, cr, client.MergeFrom(base)))
}

func (r *GithubOrgRepositoryScanReconciler) patchStatus(ctx context.Context, base, scan *v1.GithubOrgRepositoryScan) error {
	if equalStatus(base.Status, scan.Status) {
		return nil
	}
	return client.IgnoreNotFound(r.Status().Patch(ctx, scan, client.MergeFrom(base)))
}

func equalStatus(a, b v1.GithubOrgRepositoryScanStatus) bool {
	return a.ScannerGithub == b.ScannerGithub && a.InstallationID == b.InstallationID &&
		a.ScanGeneration == b.ScanGeneration && a.CurrentGeneration == b.CurrentGeneration &&
		a.Repositories == b.Repositories && a.PendingRepositories == b.PendingRepositories &&
		a.UndeterminedRepositories == b.UndeterminedRepositories && a.Error == b.Error &&
		a.PassStartTime.Equal(b.PassStartTime) && a.LastCompletedTime.Equal(b.LastCompletedTime) &&
		a.RateLimitedUntil.Equal(b.RateLimitedUntil)
}

func (r *GithubOrgRepositoryScanReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("githuborgrepositoryscan").
		// Status writes must not retrigger: scheduling is driven by RequeueAfter.
		For(&v1.GithubOrgRepositoryScan{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: max(r.MaxConcurrentReconciles, 1)}).
		Complete(r)
}

// reconcileResult maps a reconcile outcome to the metrics result label.
func reconcileResult(res ctrl.Result, err error) string {
	switch {
	case err != nil:
		return "error"
	case res.RequeueAfter > 0:
		return "requeue"
	default:
		return "success"
	}
}
