// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/github"
)

func factRepo(name string, state v1.GithubOrgRepositoryScanState, f v1.GithubOrgRepositoryFacts) v1.GithubOrgRepository {
	r := v1.GithubOrgRepository{Spec: v1.GithubOrgRepositorySpec{Name: name}}
	r.Status.State, r.Status.Facts, r.Status.ScanGeneration = state, f, 2
	return r
}

func TestSelectRepositoriesNeverExcludesWithoutAuthoritativeFacts(t *testing.T) {
	match := v1.RepoCondition{AllOf: []v1.RepoConditionL2{
		{Predicate: new(v1.RepoPredicateIsCode)},
		{Predicate: new(v1.RepoPredicate("custom:owners"))},
	}}
	ready := v1.GithubOrgRepositoryScanStateReady
	repos := []v1.GithubOrgRepository{
		factRepo("code-owned", ready, v1.GithubOrgRepositoryFacts{IsCode: true, Custom: map[string]bool{"owners": true}}),
		factRepo("code-unowned", ready, v1.GithubOrgRepositoryFacts{IsCode: true, Custom: map[string]bool{"owners": false}}),
		factRepo("docs", ready, v1.GithubOrgRepositoryFacts{Custom: map[string]bool{"owners": true}}),
		// Previous facts say "docs", but the last scan failed: never excluded.
		factRepo("flaky", v1.GithubOrgRepositoryScanStateUndetermined, v1.GithubOrgRepositoryFacts{Custom: map[string]bool{"owners": false}}),
		factRepo("new", v1.GithubOrgRepositoryScanStatePending, v1.GithubOrgRepositoryFacts{}),
		// Scanned before the probe was configured.
		factRepo("old-scan", ready, v1.GithubOrgRepositoryFacts{IsCode: false}),
		// Facts from the previous pass, read before this pass's write: stale.
		stale(factRepo("stale", ready, v1.GithubOrgRepositoryFacts{Custom: map[string]bool{"owners": false}})),
	}
	s := selectRepositories(match, repos, 2)
	assert.Equal(t, 7, s.repositories)
	assert.Equal(t, 1, s.matched)
	assert.Equal(t, 4, s.undetermined)
	assert.Equal(t, []string{"code-unowned", "docs"}, s.excluded)
}

func stale(r v1.GithubOrgRepository) v1.GithubOrgRepository {
	r.Status.ScanGeneration = 1
	return r
}

func TestCheckExclusionGuards(t *testing.T) {
	sel := &v1.RepositorySelector{MaxExclusions: 3, MaxExclusionGrowthPercent: new(20)}
	next := func(total int, excluded ...string) selection {
		return selection{repositories: total, excluded: excluded}
	}

	assert.Empty(t, checkExclusionGuards(sel, nil, next(10, "a", "b"), false), "20% growth is at the limit")
	assert.Contains(t, checkExclusionGuards(sel, nil, next(10, "a", "b", "c"), false), "newly exclude 3 of 10")
	assert.Empty(t, checkExclusionGuards(sel, nil, next(10, "a", "b", "c"), true), "force bypasses the ratchet")
	assert.Empty(t, checkExclusionGuards(sel, []string{"a", "b"}, next(10, "a", "b", "c"), false), "only new exclusions count")
	assert.Empty(t, checkExclusionGuards(sel, []string{"a", "b", "c"}, next(10), false), "shrinking is never limited")
	assert.Contains(t, checkExclusionGuards(sel, []string{"a", "b", "c"}, next(10, "a", "b", "c", "d"), true),
		"more than maxExclusions (3)", "force does not bypass maxExclusions")

	assert.Contains(t, checkExclusionGuards(&v1.RepositorySelector{}, nil, next(100, make([]string, 11)...), false),
		"maxExclusionGrowthPercent (10%)", "defaults apply to an unset selector")
	assert.Contains(t, checkExclusionGuards(&v1.RepositorySelector{MaxExclusionGrowthPercent: new(0)}, nil, next(100, "a"), false),
		"newly exclude 1", "0% allows no growth without force")
}

func TestSelectorDesiredSpec(t *testing.T) {
	spec := v1.GithubOrganizationRulesetSpec{
		Name: "rs", Target: v1.RulesetTargetBranch, Enforcement: v1.RulesetEnforcementActive,
		Conditions: &v1.RulesetConditions{
			RefName:        &v1.RulesetRefCondition{Include: []string{"~DEFAULT_BRANCH"}},
			RepositoryName: &v1.RulesetRepositoryNameCondition{Exclude: []string{"sandbox-*"}, Protected: new(true)},
		},
		RepositorySelector: &v1.RepositorySelector{Exclude: []string{"legacy", "docs"}},
	}
	out := selectorDesiredSpec(spec, []string{"docs", "wiki"})
	rn := out.Conditions.RepositoryName
	assert.Equal(t, []string{"~ALL"}, rn.Include)
	assert.Equal(t, []string{"docs", "legacy", "sandbox-*", "wiki"}, rn.Exclude)
	assert.True(t, *rn.Protected)
	assert.Equal(t, []string{"~DEFAULT_BRANCH"}, out.Conditions.RefName.Include)
	assert.Equal(t, []string{"sandbox-*"}, spec.Conditions.RepositoryName.Exclude, "input spec is not modified")

	noConditions := selectorDesiredSpec(v1.GithubOrganizationRulesetSpec{RepositorySelector: &v1.RepositorySelector{}}, nil)
	require.NotNil(t, noConditions.Conditions.RepositoryName)
	assert.Equal(t, []string{"~ALL"}, noConditions.Conditions.RepositoryName.Include)
	assert.Empty(t, noConditions.Conditions.RepositoryName.Exclude)

	a := payloadHash(github.SpecToGitHub(selectorDesiredSpec(spec, []string{"wiki", "docs"})))
	b := payloadHash(github.SpecToGitHub(selectorDesiredSpec(spec, []string{"docs", "wiki"})))
	c := payloadHash(github.SpecToGitHub(selectorDesiredSpec(spec, []string{"docs"})))
	assert.Equal(t, a, b, "order of exclusions does not change the payload")
	assert.NotEqual(t, a, c)
}
