// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	repoguardsapv1 "github.com/cloudoperators/repo-guard/api/v1"
	internalgithub "github.com/cloudoperators/repo-guard/internal/github"
	ghmetrics "github.com/cloudoperators/repo-guard/internal/metrics"
)

// rulesetWrites records the repository_name condition of every ruleset
// create/update the controller sends to the selector specs' mock GitHub.
type rulesetWrites struct {
	mu     sync.Mutex
	writes []rulesetWrite
	// failPUTs makes that many ruleset updates answer 503; they are not recorded.
	failPUTs atomic.Int32
	failed   atomic.Int32
}

type rulesetWrite struct {
	Name       string `json:"name"`
	Conditions struct {
		RepositoryName struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"repository_name"`
	} `json:"conditions"`
}

func (w *rulesetWrites) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/rulesets") && r.Method == http.MethodPut && w.failPUTs.Load() > 0 {
			w.failPUTs.Add(-1)
			w.failed.Add(1)
			http.Error(rw, `{"message":"Service Unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		if strings.Contains(r.URL.Path, "/rulesets") && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
			raw, _ := io.ReadAll(r.Body)
			var body rulesetWrite
			_ = json.Unmarshal(raw, &body)
			w.mu.Lock()
			w.writes = append(w.writes, body)
			w.mu.Unlock()
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
		}
		next.ServeHTTP(rw, r)
	})
}

// forRuleset returns the writes for one GitHub ruleset name.
func (w *rulesetWrites) forRuleset(name string) []rulesetWrite {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []rulesetWrite
	for _, wr := range w.writes {
		if wr.Name == name {
			out = append(out, wr)
		}
	}
	return out
}

// These specs drive the ruleset controller with hand-written repository facts:
// the GithubOrgRepository CRs and the scan's scanGeneration are set directly,
// so "a completed scan pass" is just bumping status.scanGeneration. The scan is
// created by the real sync controller; its Github is not mapped to a scanner,
// so the scan controller never touches the facts.
var _ = Describe("GithubOrganizationRuleset repositorySelector", Ordered, func() {
	const (
		selGithub = "sel-main"
		selOrg    = "sel-org"
		rsName    = "selector"
		ghRuleset = "selector-ruleset"
	)
	var (
		ctx       context.Context
		namespace string
		writes    = &rulesetWrites{}
		scanName  = RepositoryScanName(selGithub, selOrg)
	)

	getRuleset := func(name string) *repoguardsapv1.GithubOrganizationRuleset {
		rs := &repoguardsapv1.GithubOrganizationRuleset{}
		ExpectWithOffset(1, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, rs)).To(Succeed())
		return rs
	}
	readyCondition := func(rs *repoguardsapv1.GithubOrganizationRuleset) metav1.Condition {
		for _, c := range rs.Status.Conditions {
			if c.Type == "Ready" {
				return c
			}
		}
		return metav1.Condition{}
	}
	getScan := func() *repoguardsapv1.GithubOrgRepositoryScan {
		scan := &repoguardsapv1.GithubOrgRepositoryScan{}
		ExpectWithOffset(1, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: scanName}, scan)).To(Succeed())
		return scan
	}
	// completePass simulates a completed scan pass: like the scanner, it records
	// every repository's facts for the pass before the pass itself. Repositories
	// named in stale keep their older generation, as a lagging read would show.
	completePass := func(gen int64, stale ...string) {
		var repos repoguardsapv1.GithubOrgRepositoryList
		ExpectWithOffset(1, k8sClient.List(ctx, &repos, client.InNamespace(namespace))).To(Succeed())
		for i := range repos.Items {
			if cr := &repos.Items[i]; !slices.Contains(stale, cr.Spec.Name) {
				cr.Status.ScanGeneration = gen
				ExpectWithOffset(1, k8sClient.Status().Update(ctx, cr)).To(Succeed())
			}
		}
		scan := getScan()
		scan.Status.ScanGeneration, scan.Status.CurrentGeneration, scan.Status.Repositories = gen, gen, 4
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, scan)).To(Succeed())
	}
	// setFacts creates or updates a repository's facts.
	setFacts := func(name string, state repoguardsapv1.GithubOrgRepositoryScanState, isCode bool) {
		scan := getScan()
		cr := &repoguardsapv1.GithubOrgRepository{}
		key := types.NamespacedName{Namespace: namespace, Name: orgRepositoryName(selGithub, selOrg, name, int64(len(name)))}
		if err := k8sClient.Get(ctx, key, cr); err != nil {
			cr = &repoguardsapv1.GithubOrgRepository{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: namespace, Labels: map[string]string{repoScanLabelScanUID: string(scan.UID)}},
				Spec:       repoguardsapv1.GithubOrgRepositorySpec{Github: selGithub, Organization: selOrg, Name: name, RepositoryID: int64(len(name))},
			}
			ExpectWithOffset(1, k8sClient.Create(ctx, cr)).To(Succeed())
		}
		cr.Status.State = state
		cr.Status.Facts = repoguardsapv1.GithubOrgRepositoryFacts{IsCode: isCode}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, cr)).To(Succeed())
	}
	setLabel := func(name, key, value string) {
		rs := getRuleset(name)
		if value == "" {
			delete(rs.Labels, key)
		} else {
			rs.Labels[key] = value
		}
		ExpectWithOffset(1, k8sClient.Update(ctx, rs)).To(Succeed())
	}
	eventuallyReason := func(name, reason string) *repoguardsapv1.GithubOrganizationRuleset {
		var rs *repoguardsapv1.GithubOrganizationRuleset
		EventuallyWithOffset(1, func(g Gomega) {
			rs = &repoguardsapv1.GithubOrganizationRuleset{}
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, rs)).To(Succeed())
			g.Expect(readyCondition(rs).Reason).To(Equal(reason), rs.Status.Message)
		}, timeout, 250*time.Millisecond).Should(Succeed())
		return rs
	}

	BeforeAll(func() {
		ctx = context.Background()
		namespace = fmt.Sprintf("ns-sel-%08x", testRand.Uint32())
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(ensureResourceCreated(ctx, ns)).To(Succeed())

		srv := httptest.NewServer(writes.wrap(internalgithub.NewMockGitHubMux(internalgithub.MockConfig{Org: selOrg})))
		DeferCleanup(srv.Close)

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "github-sel-main-secret", Namespace: TestOperatorNamespace},
			StringData: map[string]string{"clientID": "x", "clientSecret": "x", "privateKey": generateMockPrivateKey()},
		}
		Expect(ensureResourceCreated(ctx, secret)).To(Succeed())
		gh := &repoguardsapv1.Github{
			ObjectMeta: metav1.ObjectMeta{Name: selGithub},
			Spec:       repoguardsapv1.GithubSpec{WebURL: srv.URL, V3APIURL: srv.URL + "/api/v3/", IntegrationID: 7, Secret: secret.Name},
		}
		Expect(ensureResourceCreated(ctx, gh)).To(Succeed())
		org := &repoguardsapv1.GithubOrganization{
			ObjectMeta: metav1.ObjectMeta{Name: selGithub + "--" + selOrg, Namespace: namespace},
			Spec:       repoguardsapv1.GithubOrganizationSpec{Github: selGithub, Organization: selOrg, InstallationID: 1},
		}
		Expect(ensureResourceCreated(ctx, org)).To(Succeed())

		DeferCleanup(func() {
			var list repoguardsapv1.GithubOrganizationRulesetList
			_ = k8sClient.List(ctx, &list, client.InNamespace(namespace))
			for i := range list.Items {
				_ = deleteIgnoreNotFound(ctx, k8sClient, &list.Items[i])
			}
			Eventually(func() int {
				_ = k8sClient.List(ctx, &list, client.InNamespace(namespace))
				return len(list.Items)
			}, timeout, interval).Should(BeZero())
			for _, o := range []client.Object{org, gh, secret, ns} {
				_ = deleteIgnoreNotFound(ctx, k8sClient, o)
			}
		})
	})

	newSelectorRuleset := func(name, githubName string, labels map[string]string) *repoguardsapv1.GithubOrganizationRuleset {
		return &repoguardsapv1.GithubOrganizationRuleset{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
			Spec: repoguardsapv1.GithubOrganizationRulesetSpec{
				Github: selGithub, Organization: selOrg, Name: githubName,
				Target: repoguardsapv1.RulesetTargetBranch, Enforcement: repoguardsapv1.RulesetEnforcementActive,
				Conditions: &repoguardsapv1.RulesetConditions{
					RefName:        &repoguardsapv1.RulesetRefCondition{Include: []string{"~DEFAULT_BRANCH"}},
					RepositoryName: &repoguardsapv1.RulesetRepositoryNameCondition{Exclude: []string{"sandbox-*"}},
				},
				RepositorySelector: &repoguardsapv1.RepositorySelector{
					Match: repoguardsapv1.RepoCondition{Predicate: new(repoguardsapv1.RepoPredicateIsCode)},
				},
			},
		}
	}

	It("waits with Ready=False/WaitingForRepositoryFacts until a scan pass completes", func() {
		rs := newSelectorRuleset(rsName, ghRuleset, map[string]string{
			rulesetLabelRemoveRuleset: "false",
			// A long completedTTL: fact changes must not wait for it.
			rulesetLabelCompletedTTL: "1h",
		})
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())

		rs = eventuallyReason(rsName, reasonWaitingForRepositoryFacts)
		Expect(readyCondition(rs).Status).To(Equal(metav1.ConditionFalse))
		Expect(rs.Status.State).To(Equal(repoguardsapv1.GithubOrganizationRulesetStatePending))
		Eventually(func(g Gomega) {
			g.Expect(getRuleset(rsName).Status.Message).To(ContainSubstring("no scanner Github CR is mapped"))
		}, timeout, interval).Should(Succeed())
		Expect(writes.forRuleset(ghRuleset)).To(BeEmpty())

		By("seeding facts without completing a pass: still waiting")
		setFacts("api", repoguardsapv1.GithubOrgRepositoryScanStateReady, true)
		setFacts("docs", repoguardsapv1.GithubOrgRepositoryScanStateReady, false)
		setFacts("flaky", repoguardsapv1.GithubOrgRepositoryScanStateUndetermined, false)
		setFacts("fresh", repoguardsapv1.GithubOrgRepositoryScanStatePending, false)
		Consistently(func() string { return readyCondition(getRuleset(rsName)).Reason }, 2*time.Second, 250*time.Millisecond).
			Should(Equal(reasonWaitingForRepositoryFacts))
	})

	It("refuses an exclusion growth above the ratchet without the force label", func() {
		completePass(1)
		rs := eventuallyReason(rsName, reasonExclusionGuardBlocked)
		Expect(rs.Status.Message).To(ContainSubstring("newly exclude 1 of 4 repositories (25.0%)"))
		Expect(rs.Status.RepositorySelection.Blocked).NotTo(BeEmpty())
		Expect(rs.Status.RepositorySelection.ExcludedRepositories).To(BeEmpty(), "nothing accepted yet")
		Expect(writes.forRuleset(ghRuleset)).To(BeEmpty())
	})

	It("applies include [~ALL] and excludes only definite non-matches once forced", func() {
		setLabel(rsName, rulesetLabelForceRepositorySelection, "true")
		rs := eventuallyReason(rsName, "Synced")
		Expect(rs.Status.State).To(Equal(repoguardsapv1.GithubOrganizationRulesetStateReady))
		Expect(rs.Status.RulesetID).NotTo(BeNil())

		sel := rs.Status.RepositorySelection
		Expect(sel.ScanGeneration).To(Equal(int64(1)))
		Expect(sel.ExcludedRepositories).To(Equal([]string{"docs"}), "flaky (undetermined) and fresh (pending) stay targeted")
		Expect(sel.Matched).To(Equal(1))
		Expect(sel.Undetermined).To(Equal(2))
		Expect(sel.Blocked).To(BeEmpty())

		w := writes.forRuleset(ghRuleset)
		Expect(w).To(HaveLen(1))
		Expect(w[0].Conditions.RepositoryName.Include).To(Equal([]string{"~ALL"}))
		Expect(w[0].Conditions.RepositoryName.Exclude).To(Equal([]string{"docs", "sandbox-*"}))
		setLabel(rsName, rulesetLabelForceRepositorySelection, "")
	})

	It("does not recompute or write on CR updates or fact changes within a pass", func() {
		before := getRuleset(rsName).Status.RepositorySelection.DeepCopy()

		setLabel(rsName, "touch", "1")
		setFacts("api", repoguardsapv1.GithubOrgRepositoryScanStateReady, false) // not yet a completed pass
		Consistently(func(g Gomega) {
			rs := getRuleset(rsName)
			g.Expect(rs.Status.RepositorySelection).To(Equal(before))
			g.Expect(writes.forRuleset(ghRuleset)).To(HaveLen(1))
		}, 3*time.Second, 250*time.Millisecond).Should(Succeed())
	})

	It("re-evaluates on the next completed pass despite completedTTL, and blocks growth again", func() {
		completePass(2)
		rs := eventuallyReason(rsName, reasonExclusionGuardBlocked)
		Expect(rs.Status.RepositorySelection.ScanGeneration).To(Equal(int64(2)))
		Expect(rs.Status.RepositorySelection.ExcludedRepositories).To(Equal([]string{"docs"}), "previous selection stays in effect")
		Expect(writes.forRuleset(ghRuleset)).To(HaveLen(1))
	})

	It("applies after the ratchet is raised in the spec", func() {
		rs := getRuleset(rsName)
		rs.Spec.RepositorySelector.MaxExclusionGrowthPercent = new(50)
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())

		rs = eventuallyReason(rsName, "Synced")
		Expect(rs.Status.RepositorySelection.ExcludedRepositories).To(Equal([]string{"api", "docs"}))
		w := writes.forRuleset(ghRuleset)
		Expect(w).To(HaveLen(2))
		Expect(w[1].Conditions.RepositoryName.Exclude).To(Equal([]string{"api", "docs", "sandbox-*"}))
	})

	It("does not write when a new pass yields the same selection", func() {
		lastSync := getRuleset(rsName).Status.LastSyncTime
		completePass(3)
		Eventually(func() int64 { return getRuleset(rsName).Status.RepositorySelection.ScanGeneration }, timeout, 250*time.Millisecond).
			Should(Equal(int64(3)))
		Consistently(func() int { return len(writes.forRuleset(ghRuleset)) }, 2*time.Second, 250*time.Millisecond).Should(Equal(2))
		rs := getRuleset(rsName)
		Expect(readyCondition(rs).Reason).To(Equal("Synced"))
		Expect(rs.Status.LastSyncTime).To(Equal(lastSync), "a recompute without a write must not postpone completedTTL drift correction")
	})

	It("never excludes a repository on facts older than the completed pass", func() {
		By("a repository whose facts for pass 4 are not visible yet")
		setFacts("legacy", repoguardsapv1.GithubOrgRepositoryScanStateReady, false)
		completePass(3)
		completePass(4, "legacy")
		Eventually(func() int64 { return getRuleset(rsName).Status.RepositorySelection.ScanGeneration }, timeout, 250*time.Millisecond).
			Should(Equal(int64(4)))
		sel := getRuleset(rsName).Status.RepositorySelection
		Expect(sel.ExcludedRepositories).To(Equal([]string{"api", "docs"}), "legacy's pass-3 facts are not authoritative for pass 4")
		Expect(sel.Undetermined).To(Equal(3))
		Expect(writes.forRuleset(ghRuleset)).To(HaveLen(2))

		cr := &repoguardsapv1.GithubOrgRepository{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: orgRepositoryName(selGithub, selOrg, "legacy", 6)}, cr)).To(Succeed())
		Expect(k8sClient.Delete(ctx, cr)).To(Succeed())
	})

	It("re-applies a restored selector after static targeting was used", func() {
		// Another selector ruleset keeps the org's scan (and its facts) alive;
		// otherwise dropping the last selector deletes the scan.
		keep := newSelectorRuleset("selector-keep", "selector-keep-ruleset", map[string]string{rulesetLabelDryRun: "true"})
		Expect(k8sClient.Create(ctx, keep)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, keep) })

		rs := getRuleset(rsName)
		selector := rs.Spec.RepositorySelector.DeepCopy()
		rs.Spec.RepositorySelector = nil
		rs.Spec.Conditions.RepositoryName.Include = []string{"static-repo"}
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(getRuleset(rsName).Status.RepositorySelection).To(BeNil())
			w := writes.forRuleset(ghRuleset)
			g.Expect(w[len(w)-1].Conditions.RepositoryName.Include).To(Equal([]string{"static-repo"}))
		}, timeout, 250*time.Millisecond).Should(Succeed())

		By("restoring the same selector")
		before := len(writes.forRuleset(ghRuleset))
		rs = getRuleset(rsName)
		rs.Spec.RepositorySelector = selector
		rs.Spec.Conditions.RepositoryName.Include = nil
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())
		Eventually(func(g Gomega) {
			w := writes.forRuleset(ghRuleset)
			g.Expect(len(w)).To(BeNumerically(">", before))
			g.Expect(w[len(w)-1].Conditions.RepositoryName.Include).To(Equal([]string{"~ALL"}))
			g.Expect(w[len(w)-1].Conditions.RepositoryName.Exclude).To(Equal([]string{"api", "docs", "sandbox-*"}))
		}, timeout, 250*time.Millisecond).Should(Succeed())
		eventuallyReason(rsName, "Synced")
	})

	It("retries a failed drift-correcting write instead of waiting another completedTTL", func() {
		before := len(writes.forRuleset(ghRuleset))
		writes.failPUTs.Store(1)
		DeferCleanup(func() { writes.failPUTs.Store(0) })

		By("expiring completedTTL so the next reconcile drift-corrects; that write fails")
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			rs := getRuleset(rsName)
			rs.Status.LastSyncTime = &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
			return k8sClient.Status().Update(ctx, rs)
		})).To(Succeed())
		Eventually(writes.failed.Load, timeout, 250*time.Millisecond).Should(BeEquivalentTo(1))

		By("the retry writes again even though the hash is unchanged and lastSyncTime is fresh")
		Eventually(func(g Gomega) {
			g.Expect(len(writes.forRuleset(ghRuleset))).To(BeNumerically(">", before))
			rs := getRuleset(rsName)
			g.Expect(rs.Status.State).To(Equal(repoguardsapv1.GithubOrganizationRulesetStateReady))
			g.Expect(readyCondition(rs).Reason).To(Equal("Synced"))
		}, timeout, 250*time.Millisecond).Should(Succeed())
	})

	It("republishes the selection gauge on the completedTTL shortcut (e.g. after a restart)", func() {
		rs := getRuleset(rsName)
		Expect(rs.Status.State).To(Equal(repoguardsapv1.GithubOrganizationRulesetStateReady))
		labels := prometheus.Labels{"github": selGithub, "organization": selOrg, "ruleset": ghRuleset}
		ghmetrics.RulesetSelectedRepositories.DeletePartialMatch(labels)

		Expect(len(rs.Status.RepositorySelection.ExcludedRepositories)).To(BeNumerically(">", 0), "a zero gauge would prove nothing")
		writesBefore := len(writes.forRuleset(ghRuleset))
		setLabel(rsName, "touch", "2") // reconciles through the shortcut: no recompute, no write
		Eventually(func() float64 {
			return testutil.ToFloat64(ghmetrics.RulesetSelectedRepositories.With(prometheus.Labels{
				"github": selGithub, "organization": selOrg, "ruleset": ghRuleset, "selection": "excluded"}))
		}, timeout, 250*time.Millisecond).Should(BeEquivalentTo(len(rs.Status.RepositorySelection.ExcludedRepositories)))
		Expect(writes.forRuleset(ghRuleset)).To(HaveLen(writesBefore))
	})

	It("never lets the force label bypass maxExclusions", func() {
		writesBefore := len(writes.forRuleset(ghRuleset))
		setLabel(rsName, rulesetLabelForceRepositorySelection, "true")
		rs := getRuleset(rsName)
		rs.Spec.RepositorySelector.MaxExclusions = 1
		Expect(k8sClient.Update(ctx, rs)).To(Succeed())

		rs = eventuallyReason(rsName, reasonExclusionGuardBlocked)
		Expect(rs.Status.Message).To(ContainSubstring("more than maxExclusions (1)"))
		Expect(writes.forRuleset(ghRuleset)).To(HaveLen(writesBefore))
	})

	It("reports the selection in dry run without writing to GitHub", func() {
		const dry, dryGH = "selector-dry", "selector-dry-ruleset"
		rs := newSelectorRuleset(dry, dryGH, map[string]string{rulesetLabelDryRun: "true"})
		rs.Spec.RepositorySelector.MaxExclusionGrowthPercent = new(100)
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())

		rs = eventuallyReason(dry, "DryRun")
		Expect(rs.Status.State).To(Equal(repoguardsapv1.GithubOrganizationRulesetStateReady))
		Expect(rs.Status.Message).To(ContainSubstring("dry run: 2 of 4 repositories excluded by facts, 2 undetermined"))
		Expect(rs.Status.RepositorySelection.ExcludedRepositories).To(Equal([]string{"api", "docs"}))
		Expect(rs.Status.RepositorySelection.AppliedHash).To(BeEmpty())
		Expect(rs.Status.RulesetID).To(BeNil())
		Consistently(func() []rulesetWrite { return writes.forRuleset(dryGH) }, 2*time.Second, 250*time.Millisecond).Should(BeEmpty())
	})
})
