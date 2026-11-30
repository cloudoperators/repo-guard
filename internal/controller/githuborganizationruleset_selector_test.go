// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"reflect"
	"testing"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
)

func predPtr(p v1.RepoPredicate) *v1.RepoPredicate { return &p }

// isCodeSelector matches repos whose IsCode fact is true.
func isCodeSelector(exclude ...string) *v1.RepositorySelector {
	return &v1.RepositorySelector{
		Match:   v1.RepoCondition{Predicate: predPtr("is_code")},
		Exclude: exclude,
	}
}

func det(name string, isCode bool) gatheredRepo {
	return gatheredRepo{repo: facts.RepoFacts{Name: name, IsCode: isCode}}
}

func undet(name string) gatheredRepo {
	return gatheredRepo{repo: facts.RepoFacts{Name: name}, undetermined: true}
}

func TestComputeTargets_MatchAndExclude(t *testing.T) {
	gathered := []gatheredRepo{
		det("code-a", true),
		det("docs-b", false),
		det("code-c", true),
	}
	targets, matched, undetermined := computeTargets(isCodeSelector(), gathered)
	if want := []string{"code-a", "code-c"}; !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}
	if matched != 2 {
		t.Errorf("matched = %d, want 2", matched)
	}
	if undetermined != 0 {
		t.Errorf("undetermined = %d, want 0", undetermined)
	}
}

func TestComputeTargets_ExcludeWinsOverMatch(t *testing.T) {
	gathered := []gatheredRepo{det("code-a", true), det("code-b", true)}
	targets, matched, _ := computeTargets(isCodeSelector("code-b"), gathered)
	if want := []string{"code-a"}; !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}
	// matched counts only repos evaluated via the predicate; an excluded repo is
	// skipped before evaluation, so it does not increment matched.
	if matched != 1 {
		t.Errorf("matched = %d, want 1 (excluded repo skipped before predicate)", matched)
	}
}

func TestComputeTargets_UndeterminedFailSafeIncludes(t *testing.T) {
	// A selector is always present on this path, so an unclassifiable repo is
	// fail-safe-included (stricter direction), regardless of current membership.
	gathered := []gatheredRepo{
		det("code-a", true),
		undet("mystery-b"),
		det("docs-c", false),
	}
	targets, matched, undetermined := computeTargets(isCodeSelector(), gathered)
	if want := []string{"code-a", "mystery-b"}; !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}
	if matched != 1 {
		t.Errorf("matched = %d, want 1", matched)
	}
	if undetermined != 1 {
		t.Errorf("undetermined = %d, want 1", undetermined)
	}
}

func TestComputeTargets_ExcludeAppliesToUndetermined(t *testing.T) {
	// An excluded repo is never included, even via the fail-safe fallback.
	gathered := []gatheredRepo{undet("mystery-a"), undet("mystery-b")}
	targets, _, undetermined := computeTargets(isCodeSelector("mystery-a"), gathered)
	if want := []string{"mystery-b"}; !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets = %v, want %v", targets, want)
	}
	// mystery-a is excluded before the undetermined branch, so it is not counted.
	if undetermined != 1 {
		t.Errorf("undetermined = %d, want 1 (excluded undetermined repo not counted)", undetermined)
	}
}

func TestComputeTargets_SortedAndStable(t *testing.T) {
	gathered := []gatheredRepo{det("zed", true), det("alpha", true), det("mid", true)}
	targets, _, _ := computeTargets(isCodeSelector(), gathered)
	if want := []string{"alpha", "mid", "zed"}; !reflect.DeepEqual(targets, want) {
		t.Fatalf("targets = %v, want %v (must be sorted)", targets, want)
	}
}

func TestComputeTargets_EmptyGathered(t *testing.T) {
	targets, matched, undetermined := computeTargets(isCodeSelector(), nil)
	if len(targets) != 0 || matched != 0 || undetermined != 0 {
		t.Fatalf("empty gather: got targets=%v matched=%d undetermined=%d, want all zero",
			targets, matched, undetermined)
	}
}

func TestRemovedCount(t *testing.T) {
	cases := []struct {
		name    string
		current []string
		next    []string
		want    int
	}{
		{"no change", []string{"a", "b"}, []string{"a", "b"}, 0},
		{"one removed", []string{"a", "b", "c"}, []string{"a", "c"}, 1},
		{"all removed", []string{"a", "b"}, nil, 2},
		{"additions only", []string{"a"}, []string{"a", "b", "c"}, 0},
		{"empty current", nil, []string{"a"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := removedCount(tc.current, tc.next); got != tc.want {
				t.Errorf("removedCount(%v, %v) = %d, want %d", tc.current, tc.next, got, tc.want)
			}
		})
	}
}

func TestApplySelectorToSpec_SetsIncludePreservingRefName(t *testing.T) {
	protected := true
	rs := &v1.GithubOrganizationRuleset{
		Spec: v1.GithubOrganizationRulesetSpec{
			Conditions: &v1.RulesetConditions{
				RefName:        &v1.RulesetRefCondition{Include: []string{"~DEFAULT_BRANCH"}},
				RepositoryName: &v1.RulesetRepositoryNameCondition{Protected: &protected},
			},
		},
	}
	applySelectorToSpec(rs, []string{"code-a", "code-b"})
	rn := rs.Spec.Conditions.RepositoryName
	if !reflect.DeepEqual(rn.Include, []string{"code-a", "code-b"}) {
		t.Errorf("Include = %v, want [code-a code-b]", rn.Include)
	}
	if rn.Protected == nil || !*rn.Protected {
		t.Errorf("Protected flag not preserved")
	}
	if rs.Spec.Conditions.RefName == nil || !reflect.DeepEqual(rs.Spec.Conditions.RefName.Include, []string{"~DEFAULT_BRANCH"}) {
		t.Errorf("RefName not preserved: %+v", rs.Spec.Conditions.RefName)
	}
}

func TestApplySelectorToSpec_NilConditionsInitialised(t *testing.T) {
	rs := &v1.GithubOrganizationRuleset{}
	applySelectorToSpec(rs, []string{"only"})
	if rs.Spec.Conditions == nil || rs.Spec.Conditions.RepositoryName == nil {
		t.Fatal("Conditions/RepositoryName not initialised from nil")
	}
	if !reflect.DeepEqual(rs.Spec.Conditions.RepositoryName.Include, []string{"only"}) {
		t.Errorf("Include = %v, want [only]", rs.Spec.Conditions.RepositoryName.Include)
	}
}
