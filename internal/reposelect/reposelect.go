// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// Package reposelect evaluates a GithubOrganizationRuleset repository-selector
// predicate tree against a repository's gathered facts. It is the repo-guard port
// of ruleset-reconciler's config.go Condition.Matches: the same seven leaf
// predicates and the same all_of/any_of/not/predicate semantics, re-expressed
// over the CRD's depth-limited RepoCondition types (see api/v1 for why depth is a
// finite 4). It depends only on api/v1 and internal/facts — no Kubernetes, no HTTP.
//
// The evaluator is TOTAL: it never panics even on a malformed node (more or fewer
// than one branch set), returning false for anything admission would have
// rejected. Admission (the per-level XValidation) guarantees exactly-one-branch in
// practice; this is the belt-and-braces fallback.
package reposelect

import (
	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
)

// predicates maps each RepoPredicate name to the fact it tests. It is the single
// source of truth for leaf evaluation and mirrors the CRD enum on
// v1.RepoPredicate. Adding a signal means adding one entry here and one enum value.
var predicates = map[v1.RepoPredicate]func(facts.RepoFacts) bool{
	"is_code":           func(f facts.RepoFacts) bool { return f.IsCode },
	"archived":          func(f facts.RepoFacts) bool { return f.Archived },
	"has_dep_updater":   func(f facts.RepoFacts) bool { return f.HasDepUpdater },
	"secret_scanning":   func(f facts.RepoFacts) bool { return f.SecretScanningOn },
	"ghas_enabled":      func(f facts.RepoFacts) bool { return f.GHASEnabled },
	"hyperspace_review": func(f facts.RepoFacts) bool { return f.HyperspaceBot },
	"codeql":            func(f facts.RepoFacts) bool { return f.CodeQLEnabled },
}

// evalPredicate evaluates a single leaf predicate name. An unknown name (which
// admission's enum would have rejected) is false — the safe default.
func evalPredicate(p *v1.RepoPredicate, f facts.RepoFacts) bool {
	if p == nil {
		return false
	}
	if fn, ok := predicates[*p]; ok {
		return fn(f)
	}
	return false
}

// Matches evaluates the top-level selector condition against a repo's facts.
// This is the entry point used by the controller.
func Matches(c v1.RepoCondition, f facts.RepoFacts) bool {
	switch {
	case len(c.AllOf) > 0:
		for i := range c.AllOf {
			if !matchesL2(c.AllOf[i], f) {
				return false
			}
		}
		return true
	case len(c.AnyOf) > 0:
		for i := range c.AnyOf {
			if matchesL2(c.AnyOf[i], f) {
				return true
			}
		}
		return false
	case c.Not != nil:
		return !matchesL2(*c.Not, f)
	case c.Predicate != nil:
		return evalPredicate(c.Predicate, f)
	}
	return false
}

func matchesL2(c v1.RepoConditionL2, f facts.RepoFacts) bool {
	switch {
	case len(c.AllOf) > 0:
		for i := range c.AllOf {
			if !matchesL3(c.AllOf[i], f) {
				return false
			}
		}
		return true
	case len(c.AnyOf) > 0:
		for i := range c.AnyOf {
			if matchesL3(c.AnyOf[i], f) {
				return true
			}
		}
		return false
	case c.Not != nil:
		return !matchesL3(*c.Not, f)
	case c.Predicate != nil:
		return evalPredicate(c.Predicate, f)
	}
	return false
}

func matchesL3(c v1.RepoConditionL3, f facts.RepoFacts) bool {
	switch {
	case len(c.AllOf) > 0:
		for i := range c.AllOf {
			if !matchesL4(c.AllOf[i], f) {
				return false
			}
		}
		return true
	case len(c.AnyOf) > 0:
		for i := range c.AnyOf {
			if matchesL4(c.AnyOf[i], f) {
				return true
			}
		}
		return false
	case c.Not != nil:
		return !matchesL4(*c.Not, f)
	case c.Predicate != nil:
		return evalPredicate(c.Predicate, f)
	}
	return false
}

// matchesL4 evaluates the deepest (leaf) level: predicate or negated predicate.
func matchesL4(c v1.RepoConditionL4, f facts.RepoFacts) bool {
	switch {
	case c.Not != nil:
		return !evalPredicate(c.Not, f)
	case c.Predicate != nil:
		return evalPredicate(c.Predicate, f)
	}
	return false
}
