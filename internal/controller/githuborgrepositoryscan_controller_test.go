// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	repoguardsapv1 "github.com/cloudoperators/repo-guard/api/v1"
	ghmetrics "github.com/cloudoperators/repo-guard/internal/metrics"
)

// scanMetricExists reports whether a repository scan gauge series exists for
// the namespace/github/organization triple, without creating one.
func scanMetricExists(namespace, github, organization string) bool {
	ch := make(chan prometheus.Metric, 64)
	go func() { ghmetrics.RepoScanLastCompleted.Collect(ch); close(ch) }()
	found := false
	for m := range ch {
		var pb dto.Metric
		Expect(m.Write(&pb)).To(Succeed())
		labels := map[string]string{}
		for _, lp := range pb.GetLabel() {
			labels[lp.GetName()] = lp.GetValue()
		}
		if labels["namespace"] == namespace && labels["github"] == github && labels["organization"] == organization {
			found = true
		}
	}
	return found
}

var _ = Describe("Repository fact scanner", Ordered, func() {
	var (
		ctx       context.Context
		namespace string
	)

	newRuleset := func(name, githubName string, selector bool) *repoguardsapv1.GithubOrganizationRuleset {
		rs := &repoguardsapv1.GithubOrganizationRuleset{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: namespace,
				// Keep the ruleset controller away from GitHub; only the scanner is under test.
				Labels: map[string]string{rulesetLabelAddRuleset: "false", rulesetLabelRemoveRuleset: "false"},
			},
			Spec: repoguardsapv1.GithubOrganizationRulesetSpec{
				Github: githubName, Organization: scanOrg, Name: name,
				Target: repoguardsapv1.RulesetTargetBranch, Enforcement: repoguardsapv1.RulesetEnforcementActive,
			},
		}
		if selector {
			rs.Spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
				Match: repoguardsapv1.RepoCondition{Predicate: new(repoguardsapv1.RepoPredicateIsCode)},
			}
		} else {
			rs.Spec.Conditions = &repoguardsapv1.RulesetConditions{
				RepositoryName: &repoguardsapv1.RulesetRepositoryNameCondition{Include: []string{"~ALL"}},
			}
		}
		return rs
	}

	getScan := func(githubName string) (*repoguardsapv1.GithubOrgRepositoryScan, error) {
		scan := &repoguardsapv1.GithubOrgRepositoryScan{}
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: RepositoryScanName(githubName, scanOrg)}, scan)
		return scan, err
	}

	listScans := func() []repoguardsapv1.GithubOrgRepositoryScan {
		var list repoguardsapv1.GithubOrgRepositoryScanList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(namespace))).To(Succeed())
		return list.Items
	}

	reposByName := func(scan *repoguardsapv1.GithubOrgRepositoryScan) map[string]repoguardsapv1.GithubOrgRepository {
		var list repoguardsapv1.GithubOrgRepositoryList
		Expect(k8sClient.List(ctx, &list, client.InNamespace(namespace),
			client.MatchingLabels{repoScanLabelScanUID: string(scan.UID)})).To(Succeed())
		out := map[string]repoguardsapv1.GithubOrgRepository{}
		for _, r := range list.Items {
			out[r.Spec.Name] = r
		}
		return out
	}

	BeforeAll(func() {
		ctx = context.Background()
		namespace = fmt.Sprintf("ns-scan-%08x", testRand.Uint32())
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(ensureResourceCreated(ctx, ns)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, ns) })

		By("declaring the read-only scanner Github CR")
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "github-scan-scanner-secret", Namespace: TestOperatorNamespace},
			StringData: map[string]string{"clientID": "scanner", "clientSecret": "scanner", "privateKey": generateMockPrivateKey()},
		}
		Expect(ensureResourceCreated(ctx, secret)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, secret) })
		gh := &repoguardsapv1.Github{
			ObjectMeta: metav1.ObjectMeta{Name: scanScannerGithub},
			Spec: repoguardsapv1.GithubSpec{
				WebURL:        scannerMockServer.URL,
				V3APIURL:      scannerMockServer.URL + "/api/v3/",
				IntegrationID: 42,
				Secret:        secret.Name,
			},
		}
		Expect(ensureResourceCreated(ctx, gh)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, gh) })
		Eventually(func(g Gomega) {
			latest := &repoguardsapv1.Github{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: gh.Name}, latest)).To(Succeed())
			g.Expect(latest.Status.State).To(Equal(repoguardsapv1.GithubStateRunning))
		}, timeout, interval).Should(Succeed())
	})

	It("makes no GitHub calls while no ruleset has a repositorySelector", func() {
		before := scannerMockRequests.Load()

		rs := newRuleset("static-include", scanMainGithub, false)
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, rs) })

		Consistently(func(g Gomega) {
			g.Expect(listScans()).To(BeEmpty())
			g.Expect(scannerMockRequests.Load()).To(Equal(before))
		}, 3*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("does not call GitHub for an organization whose Github has no scanner mapping", func() {
		before := scannerMockRequests.Load()

		rs := newRuleset("unmapped", "not-mapped", true)
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())

		Eventually(func(g Gomega) {
			scan, err := getScan("not-mapped")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scan.Status.Error).To(ContainSubstring("no scanner Github CR is mapped"))
		}, timeout, interval).Should(Succeed())
		Expect(scannerMockRequests.Load()).To(Equal(before))

		By("deleting the scan once no selector ruleset references the organization")
		Expect(k8sClient.Delete(ctx, rs)).To(Succeed())
		Eventually(func() bool {
			_, err := getScan("not-mapped")
			return apierrors.IsNotFound(err)
		}, timeout, interval).Should(BeTrue())
	})

	It("scans a referenced organization in chunks into GithubOrgRepository CRs", func() {
		rs := newRuleset("selector", scanMainGithub, true)
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())

		var scan *repoguardsapv1.GithubOrgRepositoryScan
		Eventually(func(g Gomega) {
			var err error
			scan, err = getScan(scanMainGithub)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scan.Status.ScanGeneration).To(BeNumerically(">=", 1))
		}, timeout, interval).Should(Succeed())

		Expect(scan.Status.ScannerGithub).To(Equal(scanScannerGithub))
		Expect(scan.Status.InstallationID).To(Equal(int64(77)))
		Expect(scan.Status.Repositories).To(Equal(5))
		Expect(scan.Status.LastCompletedTime).NotTo(BeNil())
		Expect(scan.Status.Error).To(BeEmpty())

		repos := reposByName(scan)
		Expect(repos).To(HaveLen(5))
		for name, cr := range repos {
			Expect(validation.IsDNS1123Subdomain(cr.Name)).To(BeEmpty(), name)
			Expect(cr.Spec.Github).To(Equal(scanMainGithub))
			Expect(cr.Spec.Organization).To(Equal(scanOrg))
			Expect(metav1.IsControlledBy(&cr, scan)).To(BeTrue(), name)
			Expect(cr.Status.ScanGeneration).To(BeNumerically(">=", 1), name)
		}

		odd := repos["My_Service.v2"]
		Expect(odd.Spec.RepositoryID).To(Equal(int64(503)))
		Expect(odd.Name).To(HavePrefix("scan-main--scan-org--my-service-v2-"))
		Expect(odd.Name).To(Equal(orgRepositoryName(scanMainGithub, scanOrg, "My_Service.v2", 503)))
		Expect(odd.Status.State).To(Equal(repoguardsapv1.GithubOrgRepositoryScanStateReady))
		Expect(odd.Status.Facts.Archived).To(BeTrue())
		Expect(odd.Status.Facts.IsCode).To(BeTrue())

		Expect(repos["svc-covered"].Status.Facts).To(Equal(repoguardsapv1.GithubOrgRepositoryFacts{
			IsCode: true, HasDepUpdater: true, SecretScanning: true, GHASEnabled: true, CodeQL: true,
			Custom: map[string]bool{scanProbeName: true},
		}))
		Expect(repos["docs-only"].Status.Facts).To(Equal(repoguardsapv1.GithubOrgRepositoryFacts{
			Custom: map[string]bool{scanProbeName: false},
		}))
		Expect(repos["infra"].Status.Facts.HasDepUpdater).To(BeTrue())
		Expect(repos["infra"].Status.Facts.IsCode).To(BeFalse())

		flaky := repos["flaky"]
		Expect(flaky.Status.State).To(Equal(repoguardsapv1.GithubOrgRepositoryScanStateUndetermined))
		Expect(flaky.Status.LastError).To(ContainSubstring("500"))
		Expect(scan.Status.UndeterminedRepositories).To(Equal(1))
	})

	It("pauses on a rate limit, keeps previous facts, and resumes at the reset", func() {
		scan, err := getScan(scanMainGithub)
		Expect(err).NotTo(HaveOccurred())
		completed := scan.Status.ScanGeneration
		before := reposByName(scan)

		reset := time.Now().Add(10 * time.Second)
		scannerMockRateLimit.ExhaustUntil(reset)
		DeferCleanup(func() { scannerMockRateLimit.ExhaustUntil(time.Time{}) })

		By("waiting for the next pass to hit the limit")
		Eventually(func(g Gomega) {
			scan, err = getScan(scanMainGithub)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scan.Status.RateLimitedUntil).NotTo(BeNil())
		}, timeout, 250*time.Millisecond).Should(Succeed())
		Expect(scan.Status.RateLimitedUntil.Time).To(BeTemporally("~", reset, time.Second))
		Expect(scan.Status.ScanGeneration).To(Equal(completed), "a paused pass is not complete")

		By("checking that repositories not rescanned yet kept their facts")
		for name, cr := range reposByName(scan) {
			if cr.Status.ScanGeneration > completed {
				continue // scanned in the new pass before the limit hit
			}
			Expect(cr.Status.State).To(Equal(before[name].Status.State), name)
			Expect(cr.Status.Facts).To(Equal(before[name].Status.Facts), name)
		}

		By("resuming after the reset and completing the pass")
		Eventually(func(g Gomega) {
			scan, err = getScan(scanMainGithub)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scan.Status.ScanGeneration).To(BeNumerically(">", completed))
			g.Expect(scan.Status.RateLimitedUntil).To(BeNil())
		}, 2*timeout, interval).Should(Succeed())
		Expect(time.Now()).To(BeTemporally(">=", reset))
		Expect(reposByName(scan)["svc-covered"].Status.Facts).To(Equal(before["svc-covered"].Status.Facts))
	})

	It("completes the pass when the stored repository count is stale", func() {
		// A repository CR deleted during a pass, followed by a failed status
		// write, leaves status.repositories above the real count. The scanner
		// must not mistake that for a lagging cache and wait forever.
		scan, err := getScan(scanMainGithub)
		Expect(err).NotTo(HaveOccurred())
		completed := scan.Status.ScanGeneration

		reset := time.Now().Add(5 * time.Second)
		scannerMockRateLimit.ExhaustUntil(reset)
		DeferCleanup(func() { scannerMockRateLimit.ExhaustUntil(time.Time{}) })
		Eventually(func(g Gomega) {
			scan, err = getScan(scanMainGithub)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scan.Status.RateLimitedUntil).NotTo(BeNil())
		}, timeout, 250*time.Millisecond).Should(Succeed())

		By("inflating status.repositories while the pass is paused")
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latest, err := getScan(scanMainGithub)
			if err != nil {
				return err
			}
			latest.Status.Repositories = 6
			return k8sClient.Status().Update(ctx, latest)
		})).To(Succeed())

		Eventually(func(g Gomega) {
			scan, err = getScan(scanMainGithub)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scan.Status.ScanGeneration).To(BeNumerically(">", completed))
		}, 2*timeout, interval).Should(Succeed())
		Expect(scan.Status.Repositories).To(Equal(5), "the count is corrected")
	})

	It("deletes the scan when the last selector ruleset is removed", func() {
		Expect(scanMetricExists(namespace, scanMainGithub, scanOrg)).To(BeTrue())
		rs := &repoguardsapv1.GithubOrganizationRuleset{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "selector"}, rs)).To(Succeed())
		Expect(k8sClient.Delete(ctx, rs)).To(Succeed())
		Eventually(func() bool {
			_, err := getScan(scanMainGithub)
			return apierrors.IsNotFound(err)
		}, timeout, interval).Should(BeTrue())
		Eventually(func() bool { return scanMetricExists(namespace, scanMainGithub, scanOrg) }, timeout, interval).
			Should(BeFalse(), "a deleted scan's metrics must not linger (stalled-scan alerts)")
		// envtest runs no garbage collector; the owner references asserted above
		// are what removes the GithubOrgRepository CRs in a real cluster.
	})
})

var _ = Describe("Repository scanner naming", func() {
	It("produces valid, distinct names for colliding sanitized forms", func() {
		a := orgRepositoryName("com", "acme", "My_Repo", 1)
		b := orgRepositoryName("com", "acme", "my.repo", 2)
		Expect(a).NotTo(Equal(b))
		Expect(strings.TrimSuffix(a, a[len(a)-10:])).To(Equal(strings.TrimSuffix(b, b[len(b)-10:])))
		for _, n := range []string{a, b, RepositoryScanName("Com.Enterprise", "ACME_org"), orgRepositoryName("x", "y", strings.Repeat("Z", 300), 3)} {
			Expect(validation.IsDNS1123Subdomain(n)).To(BeEmpty(), n)
		}
		Expect(orgRepositoryName("com", "acme", "renamed", 1)).To(HaveSuffix(a[len(a)-10:]), "hash follows the repository id, not the name")
	})
})
