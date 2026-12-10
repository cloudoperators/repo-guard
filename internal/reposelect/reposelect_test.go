// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package reposelect

import (
	"testing"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
)

func pred(p v1.RepoPredicate) *v1.RepoPredicate { return &p }

func TestMatches_LeafPredicate(t *testing.T) {
	c := v1.RepoCondition{Predicate: pred("is_code")}
	if !Matches(c, facts.RepoFacts{IsCode: true}) {
		t.Fatal("is_code should match a code repo")
	}
	if Matches(c, facts.RepoFacts{IsCode: false}) {
		t.Fatal("is_code should not match a non-code repo")
	}
}

func TestMatches_TopLevelNot(t *testing.T) {
	// not(archived)
	c := v1.RepoCondition{Not: &v1.RepoConditionL2{Predicate: pred("archived")}}
	if !Matches(c, facts.RepoFacts{Archived: false}) {
		t.Fatal("not(archived) should match a live repo")
	}
	if Matches(c, facts.RepoFacts{Archived: true}) {
		t.Fatal("not(archived) should not match an archived repo")
	}
}

func TestMatches_AllOfAnyOf(t *testing.T) {
	// all_of( is_code, not(archived), any_of( codeql, hyperspace_review ) )
	c := v1.RepoCondition{
		AllOf: []v1.RepoConditionL2{
			{Predicate: pred("is_code")},
			{Not: &v1.RepoConditionL3{Predicate: pred("archived")}},
			{AnyOf: []v1.RepoConditionL3{
				{Predicate: pred("codeql")},
				{Predicate: pred("hyperspace_review")},
			}},
		},
	}

	cases := []struct {
		name string
		f    facts.RepoFacts
		want bool
	}{
		{"code+live+hyperspace", facts.RepoFacts{IsCode: true, HyperspaceBot: true}, true},
		{"code+live+codeql", facts.RepoFacts{IsCode: true, CodeQLEnabled: true}, true},
		{"code+live+neither", facts.RepoFacts{IsCode: true}, false},
		{"code+archived+codeql", facts.RepoFacts{IsCode: true, Archived: true, CodeQLEnabled: true}, false},
		{"noncode+live+codeql", facts.RepoFacts{CodeQLEnabled: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Matches(c, tc.f); got != tc.want {
				t.Fatalf("Matches=%v want %v", got, tc.want)
			}
		})
	}
}

// TestMatches_FullDepth exercises all four levels: not( all_of( any_of( not(pred) ) ) ).
func TestMatches_FullDepth(t *testing.T) {
	// L1 not -> L2 allOf -> L3 anyOf -> L4 not(is_code)
	c := v1.RepoCondition{
		Not: &v1.RepoConditionL2{
			AllOf: []v1.RepoConditionL3{
				{AnyOf: []v1.RepoConditionL4{
					{Not: pred("is_code")},
				}},
			},
		},
	}
	// Inner L4 not(is_code): for a code repo => false; anyOf=>false; allOf=>false;
	// top not => true.
	if !Matches(c, facts.RepoFacts{IsCode: true}) {
		t.Fatal("expected match for code repo through 4 levels")
	}
	if Matches(c, facts.RepoFacts{IsCode: false}) {
		t.Fatal("expected no match for non-code repo through 4 levels")
	}
}

func TestMatches_EmptyNodeIsFalse(t *testing.T) {
	// A malformed/empty node (admission would reject it) must not panic and is false.
	if Matches(v1.RepoCondition{}, facts.RepoFacts{IsCode: true}) {
		t.Fatal("empty condition must be false")
	}
}

func TestMatches_UnknownPredicateIsFalse(t *testing.T) {
	c := v1.RepoCondition{Predicate: pred("not_a_real_predicate")}
	if Matches(c, facts.RepoFacts{IsCode: true}) {
		t.Fatal("unknown predicate must be false")
	}
}

// TestMatches_CoveragePolicy mirrors the real reconciler coverage predicate:
// has_dep_updater AND (codeql OR hyperspace_review).
func TestMatches_CoveragePolicy(t *testing.T) {
	c := v1.RepoCondition{
		AllOf: []v1.RepoConditionL2{
			{Predicate: pred("has_dep_updater")},
			{AnyOf: []v1.RepoConditionL3{
				{Predicate: pred("codeql")},
				{Predicate: pred("hyperspace_review")},
			}},
		},
	}
	cases := []struct {
		name string
		f    facts.RepoFacts
		want bool
	}{
		{"dep+codeql", facts.RepoFacts{HasDepUpdater: true, CodeQLEnabled: true}, true},
		{"dep+hyperspace", facts.RepoFacts{HasDepUpdater: true, HyperspaceBot: true}, true},
		{"dep only", facts.RepoFacts{HasDepUpdater: true}, false},
		{"codeql only", facts.RepoFacts{CodeQLEnabled: true}, false},
		{"none", facts.RepoFacts{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Matches(c, tc.f); got != tc.want {
				t.Fatalf("Matches=%v want %v", got, tc.want)
			}
		})
	}
}
