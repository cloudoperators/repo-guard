// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	repoguardsapv1 "github.com/cloudoperators/repo-guard/api/v1"
)

// These specs exercise only the API server's admission-time validation of
// spec.repositorySelector: that the per-level acyclic schema installs at all
// (proven by the suite reaching this point) and stays within the CEL cost
// budget, the per-node exactly-one-branch rules, the predicate-name rule
// (built-ins or custom:<name>), and the selector-vs-static-include mutual
// exclusion. They only assert on Create, so they need no GitHub access.
var _ = Describe("GithubOrganizationRuleset selector admission", func() {
	var (
		ctx       context.Context
		namespace string
		counter   int
	)

	BeforeEach(func() {
		ctx = context.Background()
		namespace = fmt.Sprintf("ns-adm-%08x", testRand.Uint32())
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
		Expect(ensureResourceCreated(ctx, ns)).To(Succeed())
		DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, ns) })
	})

	pred := func(p string) *repoguardsapv1.RepoPredicate { return new(repoguardsapv1.RepoPredicate(p)) }

	create := func(sel *repoguardsapv1.RepositorySelector, cond *repoguardsapv1.RulesetConditions) error {
		counter++
		rs := &repoguardsapv1.GithubOrganizationRuleset{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("adm-%d", counter), Namespace: namespace},
			Spec: repoguardsapv1.GithubOrganizationRulesetSpec{
				Github:             "gh-admission",
				Organization:       "acme",
				Name:               "admission-ruleset",
				Target:             repoguardsapv1.RulesetTargetBranch,
				Enforcement:        repoguardsapv1.RulesetEnforcementActive,
				Conditions:         cond,
				RepositorySelector: sel,
			},
		}
		err := k8sClient.Create(ctx, rs)
		if err == nil {
			DeferCleanup(func() { _ = deleteIgnoreNotFound(ctx, k8sClient, rs) })
		}
		return err
	}

	leaf := func(p string) *repoguardsapv1.RepositorySelector {
		return &repoguardsapv1.RepositorySelector{Match: repoguardsapv1.RepoCondition{Predicate: pred(p)}}
	}

	It("still accepts a ruleset without a selector", func() {
		Expect(create(nil, &repoguardsapv1.RulesetConditions{
			RepositoryName: &repoguardsapv1.RulesetRepositoryNameCondition{Include: []string{"~ALL"}},
		})).To(Succeed())
	})

	It("accepts a full depth-4 tree", func() {
		// not(allOf(anyOf(not(is_code)))) touches every level.
		Expect(create(&repoguardsapv1.RepositorySelector{
			Match: repoguardsapv1.RepoCondition{
				Not: &repoguardsapv1.RepoConditionL2{
					AllOf: []repoguardsapv1.RepoConditionL3{
						{AnyOf: []repoguardsapv1.RepoConditionL4{{Not: pred("is_code")}}},
					},
				},
			},
			Exclude:                   []string{"legacy"},
			MaxExclusions:             100,
			MaxExclusionGrowthPercent: new(0),
		}, nil)).To(Succeed())
	})

	It("accepts a maximally wide tree within the CEL cost budget", func() {
		l4 := make([]repoguardsapv1.RepoConditionL4, 8)
		for i := range l4 {
			l4[i] = repoguardsapv1.RepoConditionL4{Predicate: pred("custom:" + strings.Repeat("a", 63))}
		}
		l3 := make([]repoguardsapv1.RepoConditionL3, 8)
		for i := range l3 {
			l3[i] = repoguardsapv1.RepoConditionL3{AnyOf: l4}
		}
		l2 := make([]repoguardsapv1.RepoConditionL2, 8)
		for i := range l2 {
			l2[i] = repoguardsapv1.RepoConditionL2{AllOf: l3}
		}
		Expect(create(&repoguardsapv1.RepositorySelector{Match: repoguardsapv1.RepoCondition{AnyOf: l2}}, nil)).To(Succeed())
	})

	DescribeTable("accepts every built-in and well-formed custom predicate",
		func(p string) { Expect(create(leaf(p), nil)).To(Succeed()) },
		Entry(nil, "is_code"),
		Entry(nil, "archived"),
		Entry(nil, "has_dep_updater"),
		Entry(nil, "secret_scanning"),
		Entry(nil, "ghas_enabled"),
		Entry(nil, "codeql"),
		Entry(nil, "custom:review-bot"),
		Entry(nil, "custom:a"),
		Entry(nil, "custom:"+strings.Repeat("a", 63)),
	)

	const badPredicate = "predicate must be one of"
	DescribeTable("rejects malformed predicates",
		func(p, wantMsg string) {
			err := create(leaf(p), nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(wantMsg))
		},
		Entry("unknown built-in", "not_a_real_predicate", badPredicate),
		Entry("removed hyperspace_review", "hyperspace_review", badPredicate),
		Entry("custom without name", "custom:", badPredicate),
		Entry("custom with uppercase", "custom:Review", badPredicate),
		Entry("custom with underscore", "custom:review_bot", badPredicate),
		Entry("custom with trailing hyphen", "custom:review-", badPredicate),
		Entry("custom with leading hyphen", "custom:-review", badPredicate),
		Entry("wrong prefix", "probe:review", badPredicate),
		Entry("custom name too long", "custom:"+strings.Repeat("a", 64), "may not be longer than 70"),
	)

	It("rejects malformed predicates at the deepest level too", func() {
		err := create(&repoguardsapv1.RepositorySelector{Match: repoguardsapv1.RepoCondition{
			AllOf: []repoguardsapv1.RepoConditionL2{{AnyOf: []repoguardsapv1.RepoConditionL3{{
				AllOf: []repoguardsapv1.RepoConditionL4{{Not: pred("custom:Bad")}},
			}}}},
		}}, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("predicate must be one of"))
	})

	It("rejects a node that sets more than one branch", func() {
		err := create(&repoguardsapv1.RepositorySelector{Match: repoguardsapv1.RepoCondition{
			Predicate: pred("is_code"),
			AllOf:     []repoguardsapv1.RepoConditionL2{{Predicate: pred("archived")}},
		}}, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("exactly one"))
	})

	It("rejects an empty node", func() {
		err := create(&repoguardsapv1.RepositorySelector{Match: repoguardsapv1.RepoCondition{}}, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("exactly one"))
	})

	It("rejects a leaf that sets both not and predicate", func() {
		err := create(&repoguardsapv1.RepositorySelector{Match: repoguardsapv1.RepoCondition{
			AllOf: []repoguardsapv1.RepoConditionL2{{AllOf: []repoguardsapv1.RepoConditionL3{{
				AnyOf: []repoguardsapv1.RepoConditionL4{{Not: pred("is_code"), Predicate: pred("archived")}},
			}}}},
		}}, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("exactly one of not/predicate"))
	})

	It("rejects more than 8 children", func() {
		children := make([]repoguardsapv1.RepoConditionL2, 9)
		for i := range children {
			children[i] = repoguardsapv1.RepoConditionL2{Predicate: pred("is_code")}
		}
		Expect(create(&repoguardsapv1.RepositorySelector{Match: repoguardsapv1.RepoCondition{AllOf: children}}, nil)).NotTo(Succeed())
	})

	It("rejects out-of-range guard values", func() {
		sel := leaf("is_code")
		sel.MaxExclusionGrowthPercent = new(101)
		Expect(create(sel, nil)).NotTo(Succeed())

		sel = leaf("is_code")
		sel.MaxExclusions = 2001
		Expect(create(sel, nil)).NotTo(Succeed())

		sel = leaf("is_code")
		sel.MaxExclusions = -1
		Expect(create(sel, nil)).NotTo(Succeed())
	})

	It("rejects a selector together with a static include list", func() {
		err := create(leaf("is_code"), &repoguardsapv1.RulesetConditions{
			RepositoryName: &repoguardsapv1.RulesetRepositoryNameCondition{Include: []string{"static-repo"}},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("mutually exclusive"))
	})

	It("accepts a selector alongside ref and exclude conditions", func() {
		Expect(create(leaf("is_code"), &repoguardsapv1.RulesetConditions{
			RefName:        &repoguardsapv1.RulesetRefCondition{Include: []string{"~DEFAULT_BRANCH"}},
			RepositoryName: &repoguardsapv1.RulesetRepositoryNameCondition{Exclude: []string{"legacy-*"}},
		})).To(Succeed())
	})
})
