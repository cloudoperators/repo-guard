// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
	"github.com/cloudoperators/repo-guard/internal/ghrest"
)

const (
	// orgRepoLabelGithubName is the index label written onto every GithubOrgRepository
	// CR so the ruleset selector can list by githubName + org without a field index.
	orgRepoLabelGithubName = "repo-guard.cloudoperators.dev/githubName"

	// orgRepoLabelOrg is the index label written onto every GithubOrgRepository CR.
	orgRepoLabelOrg = "repo-guard.cloudoperators.dev/org"

	// orgRepoLabelFactScanTTL is read from the GithubOrganization CR to determine
	// how often this controller should re-scan the org's repositories for fresh facts.
	// Floored at orgRepoFactScanTTLFloor. Default when absent: 6h.
	orgRepoLabelFactScanTTL = "repo-guard.cloudoperators.dev/factScanTTL"

	// orgRepoFactScanTTLFloor is the minimum effective scan interval.
	orgRepoFactScanTTLFloor = time.Hour

	// orgRepoFactScanTTLDefault is the scan interval when no label is set.
	orgRepoFactScanTTLDefault = 6 * time.Hour
)

// GithubOrgRepositoryReconciler reconciles GithubOrganization objects and
// maintains one GithubOrgRepository CR per repository in the org. Facts
// (language classification, security posture, tooling) are gathered from the
// GitHub API on each scan and persisted in status.traits so the ruleset
// selector can evaluate predicates without calling GitHub directly.
type GithubOrgRepositoryReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	MaxConcurrentReconciles int
	FactsClientMaxRetries   int // 0 → defaults to 5
}

// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborgrepositories,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborgrepositories/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githuborganizations,verbs=get;list;watch

func (r *GithubOrgRepositoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := ctrllog.FromContext(ctx)

	// Fetch the owning GithubOrganization CR.
	org := &v1.GithubOrganization{}
	if err := r.Get(ctx, req.NamespacedName, org); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	githubName := org.Spec.Github
	orgName := org.Spec.Organization
	ttl := orgRepoScanTTL(org)

	l.Info("reconciling org repository facts", "githubName", githubName, "org", orgName, "ttl", ttl)

	// TTL short-circuit: list existing Repository CRs and check the most recent
	// scan time. If fresh enough, just requeue for the next window.
	var existing v1.GithubOrgRepositoryList
	if err := r.List(ctx, &existing, client.InNamespace(req.Namespace),
		client.MatchingLabels{orgRepoLabelGithubName: githubName, orgRepoLabelOrg: orgName},
	); err != nil {
		return reconcile.Result{}, fmt.Errorf("list org repo CRs: %w", err)
	}
	if len(existing.Items) > 0 {
		var latest time.Time
		for _, repo := range existing.Items {
			if repo.Status.LastScanTime != nil && repo.Status.LastScanTime.Time.After(latest) {
				latest = repo.Status.LastScanTime.Time
			}
		}
		if age := time.Since(latest); age < ttl {
			remaining := ttl - age
			l.Info("facts are fresh; skipping scan", "age", age.Round(time.Second), "remaining", remaining.Round(time.Second))
			return reconcile.Result{RequeueAfter: remaining}, nil
		}
	}

	// Resolve the GitHub client for this org.
	cc := GithubClients[githubName]
	if cc == nil {
		return reconcile.Result{}, fmt.Errorf("github client %q not initialised", githubName)
	}
	cli, err := cc.NewInstallationClient(org.Spec.InstallationID)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("installation client: %w", err)
	}
	maxRetries := r.FactsClientMaxRetries
	if maxRetries <= 0 {
		maxRetries = 5
	}
	factsClient := &ghrest.Client{
		HTTP:       cli.Client(),
		BaseURL:    strings.TrimRight(cli.BaseURL(), "/"),
		MaxRetries: maxRetries,
	}
	gatherer := facts.NewGatherer(factsClient, orgName)

	// List repos and gather facts for each.
	repos, err := gatherer.ListRepos(ctx)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("list repos for %s/%s: %w", githubName, orgName, err)
	}

	type repoResult struct {
		name         string
		facts        facts.RepoFacts
		undetermined bool
		errMsg       string
	}
	results := make([]repoResult, 0, len(repos))
	for _, repo := range repos {
		f, ferr := gatherer.GatherFacts(ctx, repo)
		if ferr != nil {
			if ctx.Err() != nil {
				// Context cancelled — abort cleanly; controller-runtime will retry.
				return reconcile.Result{}, fmt.Errorf("gather aborted: %w", ctx.Err())
			}
			l.Info("could not gather facts for repo; marking Undetermined",
				"repo", repo.Name, "error", ferr.Error())
			results = append(results, repoResult{
				name:         repo.Name,
				undetermined: true,
				errMsg:       ferr.Error(),
			})
			continue
		}
		results = append(results, repoResult{name: repo.Name, facts: f})
	}

	// Build a set of current repo names for stale-CR pruning.
	liveNames := make(map[string]bool, len(results))
	for _, r := range results {
		liveNames[r.name] = true
	}

	scanTime := metav1.Now()

	// Upsert one GithubOrgRepository CR per repo.
	for _, res := range results {
		crName := orgRepoCRName(githubName, orgName, res.name)
		cr := &v1.GithubOrgRepository{}
		cr.Name = crName
		cr.Namespace = req.Namespace

		_, upsertErr := ctrl.CreateOrUpdate(ctx, r.Client, cr, func() error {
			// Spec is identity-only and immutable after creation.
			cr.Spec.GithubName = githubName
			cr.Spec.Organization = orgName
			cr.Spec.Name = res.name

			// Index labels enable list-by-label in runSelector.
			if cr.Labels == nil {
				cr.Labels = map[string]string{}
			}
			cr.Labels[orgRepoLabelGithubName] = githubName
			cr.Labels[orgRepoLabelOrg] = orgName

			// ownerRef so the CR is GC'd when the GithubOrganization is deleted.
			return ctrl.SetControllerReference(org, cr, r.Scheme)
		})
		if upsertErr != nil {
			l.Error(upsertErr, "upsert GithubOrgRepository CR failed", "cr", crName)
			continue
		}

		// Status is a subresource — update separately. cr already has the
		// current resourceVersion populated by CreateOrUpdate, so no extra Get.
		if res.undetermined {
			cr.Status.ScanState = v1.GithubOrgRepositoryScanStateUndetermined
			cr.Status.LastError = res.errMsg
		} else {
			f := res.facts
			cr.Status.ScanState = v1.GithubOrgRepositoryScanStateReady
			cr.Status.LastError = ""
			cr.Status.Traits = v1.GithubOrgRepositoryTraits{
				IsCode:           f.IsCode,
				Archived:         f.Archived,
				HasDepUpdater:    f.HasDepUpdater,
				SecretScanningOn: f.SecretScanningOn,
				GHASEnabled:      f.GHASEnabled,
				HyperspaceBot:    f.HyperspaceBot,
				CodeQLEnabled:    f.CodeQLEnabled,
			}
		}
		cr.Status.LastScanTime = &scanTime

		if statusErr := r.Status().Update(ctx, cr); statusErr != nil {
			l.Error(statusErr, "status update for GithubOrgRepository failed", "cr", crName)
		}
	}

	// Prune CRs for repos that no longer exist in GitHub.
	for _, cr := range existing.Items {
		if !liveNames[cr.Spec.Name] {
			l.Info("pruning stale GithubOrgRepository CR", "cr", cr.Name, "repo", cr.Spec.Name)
			if delErr := r.Delete(ctx, &cr); delErr != nil && !apierrors.IsNotFound(delErr) {
				l.Error(delErr, "delete stale GithubOrgRepository CR failed", "cr", cr.Name)
			}
		}
	}

	l.Info("org repository facts scan complete",
		"githubName", githubName, "org", orgName,
		"repos", len(results), "nextScanIn", ttl.Round(time.Second))
	return reconcile.Result{RequeueAfter: ttl}, nil
}

// orgRepoCRName returns the canonical name for a GithubOrgRepository CR,
// following the <githubName>--<org>--<repo> convention used by GithubTeam CRs.
func orgRepoCRName(githubName, org, repo string) string {
	return fmt.Sprintf("%s--%s--%s",
		strings.ToLower(githubName),
		strings.ToLower(org),
		strings.ToLower(repo))
}

// orgRepoScanTTL resolves the effective fact-scan interval from the
// factScanTTL label on the GithubOrganization CR, floored at
// orgRepoFactScanTTLFloor. An absent or unparseable label uses the default.
func orgRepoScanTTL(org *v1.GithubOrganization) time.Duration {
	ttl := orgRepoFactScanTTLDefault
	if s := org.Labels[orgRepoLabelFactScanTTL]; s != "" {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			ttl = d
		}
	}
	if ttl < orgRepoFactScanTTLFloor {
		ttl = orgRepoFactScanTTLFloor
	}
	return ttl
}

func (r *GithubOrgRepositoryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("GithubOrgRepositoryReconciler").
		For(&v1.GithubOrganization{}).
		Owns(&v1.GithubOrgRepository{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}
