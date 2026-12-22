// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package reposelect

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
)

func pred(p v1.RepoPredicate) *v1.RepoPredicate { return &p }

func TestMatchesLeafPredicate(t *testing.T) {
	c := v1.RepoCondition{Predicate: pred(v1.RepoPredicateIsCode)}
	assert.True(t, Matches(c, facts.RepoFacts{IsCode: true}))
	assert.False(t, Matches(c, facts.RepoFacts{}))
}

func TestMatchesEveryBuiltin(t *testing.T) {
	cases := map[v1.RepoPredicate]facts.RepoFacts{
		v1.RepoPredicateIsCode:         {IsCode: true},
		v1.RepoPredicateArchived:       {Archived: true},
		v1.RepoPredicateHasDepUpdater:  {HasDepUpdater: true},
		v1.RepoPredicateSecretScanning: {SecretScanningOn: true},
		v1.RepoPredicateGHASEnabled:    {GHASEnabled: true},
		v1.RepoPredicateCodeQL:         {CodeQLEnabled: true},
	}
	require.Len(t, cases, len(builtins), "every builtin needs a case")
	for p, f := range cases {
		t.Run(string(p), func(t *testing.T) {
			c := v1.RepoCondition{Predicate: pred(p)}
			assert.True(t, Matches(c, f))
			assert.False(t, Matches(c, facts.RepoFacts{}))
		})
	}
}

func TestMatchesTopLevelNot(t *testing.T) {
	c := v1.RepoCondition{Not: &v1.RepoConditionL2{Predicate: pred(v1.RepoPredicateArchived)}}
	assert.True(t, Matches(c, facts.RepoFacts{}))
	assert.False(t, Matches(c, facts.RepoFacts{Archived: true}))
}

func TestMatchesCustomProbe(t *testing.T) {
	c := v1.RepoCondition{Predicate: pred("custom:review-bot")}
	assert.True(t, Matches(c, facts.RepoFacts{Custom: map[string]bool{"review-bot": true}}))
	assert.False(t, Matches(c, facts.RepoFacts{Custom: map[string]bool{"review-bot": false}}))
	assert.False(t, Matches(c, facts.RepoFacts{}), "an ungathered probe is false")
}

// TestMatchesCoveragePolicy mirrors the motivating policy:
// all_of(is_code, not(archived), has_dep_updater, any_of(codeql, custom:review-bot)).
func TestMatchesCoveragePolicy(t *testing.T) {
	c := v1.RepoCondition{
		AllOf: []v1.RepoConditionL2{
			{Predicate: pred(v1.RepoPredicateIsCode)},
			{Not: &v1.RepoConditionL3{Predicate: pred(v1.RepoPredicateArchived)}},
			{Predicate: pred(v1.RepoPredicateHasDepUpdater)},
			{AnyOf: []v1.RepoConditionL3{
				{Predicate: pred(v1.RepoPredicateCodeQL)},
				{Predicate: pred("custom:review-bot")},
			}},
		},
	}
	bot := map[string]bool{"review-bot": true}
	cases := []struct {
		name string
		f    facts.RepoFacts
		want bool
	}{
		{"code+dep+bot", facts.RepoFacts{IsCode: true, HasDepUpdater: true, Custom: bot}, true},
		{"code+dep+codeql", facts.RepoFacts{IsCode: true, HasDepUpdater: true, CodeQLEnabled: true}, true},
		{"code+dep only", facts.RepoFacts{IsCode: true, HasDepUpdater: true}, false},
		{"archived", facts.RepoFacts{IsCode: true, HasDepUpdater: true, CodeQLEnabled: true, Archived: true}, false},
		{"no code", facts.RepoFacts{HasDepUpdater: true, CodeQLEnabled: true}, false},
		{"no dep updater", facts.RepoFacts{IsCode: true, CodeQLEnabled: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Matches(c, tc.f))
		})
	}
}

// TestMatchesFullDepth exercises all four levels: not(allOf(anyOf(not(is_code)))).
func TestMatchesFullDepth(t *testing.T) {
	c := v1.RepoCondition{
		Not: &v1.RepoConditionL2{
			AllOf: []v1.RepoConditionL3{
				{AnyOf: []v1.RepoConditionL4{{Not: pred(v1.RepoPredicateIsCode)}}},
			},
		},
	}
	assert.True(t, Matches(c, facts.RepoFacts{IsCode: true}))
	assert.False(t, Matches(c, facts.RepoFacts{}))
}

func TestMatchesMalformedIsFalse(t *testing.T) {
	assert.False(t, Matches(v1.RepoCondition{}, facts.RepoFacts{IsCode: true}), "empty node")
	twoBranches := v1.RepoCondition{
		Predicate: pred(v1.RepoPredicateIsCode),
		AllOf:     []v1.RepoConditionL2{{Predicate: pred(v1.RepoPredicateIsCode)}},
	}
	assert.False(t, Matches(twoBranches, facts.RepoFacts{IsCode: true}), "two branches")
	assert.False(t, Matches(v1.RepoCondition{Predicate: pred("bogus")}, facts.RepoFacts{IsCode: true}), "unknown predicate")
	nested := v1.RepoCondition{AllOf: []v1.RepoConditionL2{{}}}
	assert.False(t, Matches(nested, facts.RepoFacts{IsCode: true}), "empty nested node")
}

func TestPredicatesAndNeeds(t *testing.T) {
	c := v1.RepoCondition{
		AnyOf: []v1.RepoConditionL2{
			{Predicate: pred(v1.RepoPredicateGHASEnabled)},
			{Not: &v1.RepoConditionL3{Predicate: pred(v1.RepoPredicateArchived)}},
			{AllOf: []v1.RepoConditionL3{
				{Predicate: pred("custom:a")},
				{Not: &v1.RepoConditionL4{Not: pred("custom:b")}},
				{AnyOf: []v1.RepoConditionL4{{Predicate: pred("custom:a")}, {Not: pred(v1.RepoPredicateGHASEnabled)}}},
			}},
		},
	}
	assert.Equal(t, []v1.RepoPredicate{"archived", "custom:a", "custom:b", "ghas_enabled"}, Predicates(c))
	assert.Equal(t, facts.Need{SecurityAndAnalysis: true, Custom: []string{"a", "b"}}, Needs(c))

	assert.Equal(t, facts.Need{IsCode: true, DepUpdater: true, CodeQL: true},
		Needs(v1.RepoCondition{AllOf: []v1.RepoConditionL2{
			{Predicate: pred(v1.RepoPredicateIsCode)},
			{Predicate: pred(v1.RepoPredicateHasDepUpdater)},
			{Predicate: pred(v1.RepoPredicateCodeQL)},
		}}))
}

func TestValidate(t *testing.T) {
	cfg := facts.DefaultConfig()
	cfg.Probes = []facts.Probe{{Name: "review-bot", Path: "x.json", JSONPath: "a", Equals: json.RawMessage(`true`)}}

	ok := v1.RepoCondition{AllOf: []v1.RepoConditionL2{
		{Predicate: pred(v1.RepoPredicateIsCode)},
		{Predicate: pred("custom:review-bot")},
	}}
	require.NoError(t, Validate(ok, cfg))

	bad := v1.RepoCondition{AllOf: []v1.RepoConditionL2{
		{Predicate: pred("custom:missing")},
		{Predicate: pred("bogus")},
	}}
	err := Validate(bad, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"custom:missing" references a probe that is not configured`)
	assert.Contains(t, err.Error(), `unknown predicate "bogus"`)
}
