// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	repoguardsapv1 "github.com/cloudoperators/repo-guard/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// These specs exercise only the API server's admission-time validation of the
// RepositorySelector predicate tree: structural OpenAPI v3 (the per-level types
// must be acyclic to install at all — proven by the suite reaching this point),
// the per-node exactly-one-branch XValidation, and the spec-level
// selector-vs-static mutual-exclusion rule. They create CRs directly and assert
// only on the Create outcome, so they need no GitHub org, credentials, or
// reconcile — validation runs before anything is persisted.
var _ = Describe("GithubOrganizationRuleset selector admission", func() {
	var (
		ctx       context.Context
		namespace string
		nsObj     *v1.Namespace
		counter   int
	)

	BeforeEach(func() {
		ctx = context.Background()
		namespace = fmt.Sprintf("ns-adm-%08x", testRand.Uint32())
		nsObj = &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(ensureResourceCreated(ctx, nsObj)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, nsObj) })
	})

	// baseSpec returns a minimal-but-valid ruleset spec (everything required set)
	// so that the only thing under test is the selector / conditions fields each
	// case overrides.
	baseSpec := func() repoguardsapv1.GithubOrganizationRulesetSpec {
		return repoguardsapv1.GithubOrganizationRulesetSpec{
			Github:       "gh-admission",
			Organization: "acme",
			Name:         "admission-ruleset",
			Target:       repoguardsapv1.RulesetTargetBranch,
			Enforcement:  repoguardsapv1.RulesetEnforcementActive,
		}
	}

	newRuleset := func(spec repoguardsapv1.GithubOrganizationRulesetSpec) *repoguardsapv1.GithubOrganizationRuleset {
		counter++
		return &repoguardsapv1.GithubOrganizationRuleset{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("adm-%d", counter),
				Namespace: namespace,
			},
			Spec: spec,
		}
	}

	predPtr := func(p repoguardsapv1.RepoPredicate) *repoguardsapv1.RepoPredicate { return &p }

	It("accepts a full depth-4 selector tree", func() {
		// not( all_of( any_of( not(is_code) ) ) ) — exercises every level and the
		// full-subtree `not` at L1/L4. This proves the acyclic per-level schema
		// both installs AND stays within the CEL cost budget (the MaxItems bound
		// on the allOf/anyOf arrays is what keeps the aggregate rule cost legal).
		spec := baseSpec()
		spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{
				Not: &repoguardsapv1.RepoConditionL2{
					AllOf: []repoguardsapv1.RepoConditionL3{
						{AnyOf: []repoguardsapv1.RepoConditionL4{
							{Not: predPtr("is_code")},
						}},
					},
				},
			},
		}
		rs := newRuleset(spec)
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, rs) })
	})

	It("accepts a simple leaf-predicate selector", func() {
		spec := baseSpec()
		spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{Predicate: predPtr("is_code")},
		}
		rs := newRuleset(spec)
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, rs) })
	})

	It("rejects a node that sets more than one branch", func() {
		// predicate AND allOf set on the same node violates exactly-one-branch.
		spec := baseSpec()
		spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{
				Predicate: predPtr("is_code"),
				AllOf: []repoguardsapv1.RepoConditionL2{
					{Predicate: predPtr("archived")},
				},
			},
		}
		rs := newRuleset(spec)
		err := k8sClient.Create(ctx, rs)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("exactly one"))
	})

	It("rejects a node with no branch set", func() {
		// An empty node also violates exactly-one-branch (size()==1 fails at 0).
		spec := baseSpec()
		spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{},
		}
		rs := newRuleset(spec)
		Expect(k8sClient.Create(ctx, rs)).NotTo(Succeed())
	})

	It("rejects setting both repositorySelector and a static include list", func() {
		spec := baseSpec()
		spec.Conditions = &repoguardsapv1.RulesetConditions{
			RepositoryName: &repoguardsapv1.RulesetRepositoryNameCondition{
				Include: []string{"static-repo"},
			},
		}
		spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{Predicate: predPtr("is_code")},
		}
		rs := newRuleset(spec)
		err := k8sClient.Create(ctx, rs)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("mutually exclusive"))
	})

	It("accepts a selector with an empty static include block present", func() {
		// The mutual-exclusion rule only fires when the static include is non-empty,
		// so a selector alongside an otherwise-populated conditions block (ref name
		// only) must still be accepted.
		spec := baseSpec()
		spec.Conditions = &repoguardsapv1.RulesetConditions{
			RefName: &repoguardsapv1.RulesetRefCondition{Include: []string{"~DEFAULT_BRANCH"}},
		}
		spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{Predicate: predPtr("is_code")},
		}
		rs := newRuleset(spec)
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, rs) })
	})

	It("rejects an unknown predicate name", func() {
		spec := baseSpec()
		spec.RepositorySelector = &repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{Predicate: predPtr("not_a_real_predicate")},
		}
		rs := newRuleset(spec)
		Expect(k8sClient.Create(ctx, rs)).NotTo(Succeed())
	})
})
