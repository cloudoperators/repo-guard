// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// Package reposelect evaluates a repository-selector predicate tree
// (api/v1.RepoCondition) against a repository's gathered facts, and derives
// which facts a tree needs so the gatherer only spends API calls on those. It
// depends only on api/v1 and internal/facts: no Kubernetes, no HTTP.
//
// The evaluator is total: it never panics on a malformed node (zero or several
// branches set) and returns false for anything admission would have rejected.
package reposelect

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/cloudoperators/repo-guard/internal/facts"
)

// builtins maps each built-in predicate to the fact it reads and the gathering
// it needs. Adding a built-in means adding one entry here and extending the CEL
// rule on v1.RepoPredicate.
var builtins = map[v1.RepoPredicate]struct {
	eval func(facts.RepoFacts) bool
	need func(*facts.Need)
}{
	v1.RepoPredicateIsCode: {
		func(f facts.RepoFacts) bool { return f.IsCode },
		func(n *facts.Need) { n.IsCode = true },
	},
	v1.RepoPredicateArchived: {
		func(f facts.RepoFacts) bool { return f.Archived },
		func(*facts.Need) {}, // free with the listing
	},
	v1.RepoPredicateHasDepUpdater: {
		func(f facts.RepoFacts) bool { return f.HasDepUpdater },
		func(n *facts.Need) { n.DepUpdater = true },
	},
	v1.RepoPredicateSecretScanning: {
		func(f facts.RepoFacts) bool { return f.SecretScanningOn },
		func(n *facts.Need) { n.SecurityAndAnalysis = true },
	},
	v1.RepoPredicateGHASEnabled: {
		func(f facts.RepoFacts) bool { return f.GHASEnabled },
		func(n *facts.Need) { n.SecurityAndAnalysis = true },
	},
	v1.RepoPredicateCodeQL: {
		func(f facts.RepoFacts) bool { return f.CodeQLEnabled },
		func(n *facts.Need) { n.CodeQL = true },
	},
}

// customName returns the probe name of a custom:<name> predicate.
func customName(p v1.RepoPredicate) (string, bool) {
	return strings.CutPrefix(string(p), v1.RepoPredicateCustomPrefix)
}

// evalPredicate evaluates one leaf. Unknown names are false (the safe default).
func evalPredicate(p *v1.RepoPredicate, f facts.RepoFacts) bool {
	if p == nil {
		return false
	}
	if b, ok := builtins[*p]; ok {
		return b.eval(f)
	}
	if name, ok := customName(*p); ok {
		return f.Custom[name]
	}
	return false
}

// Matches evaluates the selector tree against a repository's facts.
func Matches(c v1.RepoCondition, f facts.RepoFacts) bool {
	return eval(node(c), f)
}

// Predicates returns every predicate referenced by the tree, deduplicated and sorted.
func Predicates(c v1.RepoCondition) []v1.RepoPredicate {
	var out []v1.RepoPredicate
	walk(node(c), func(p v1.RepoPredicate) { out = append(out, p) })
	slices.Sort(out)
	return slices.Compact(out)
}

// Needs returns the facts the tree references, for facts.Gatherer.GatherFacts.
func Needs(c v1.RepoCondition) facts.Need {
	var n facts.Need
	for _, p := range Predicates(c) {
		if b, ok := builtins[p]; ok {
			b.need(&n)
		} else if name, ok := customName(p); ok {
			n.Custom = append(n.Custom, name)
		}
	}
	return n
}

// Validate reports predicates the tree references that cannot be evaluated:
// unknown built-ins and custom:<name> references to probes missing from cfg.
// Admission only checks the shape of a predicate, so this must run before a
// selector is acted on.
func Validate(c v1.RepoCondition, cfg facts.Config) error {
	var errs []error
	for _, p := range Predicates(c) {
		if _, ok := builtins[p]; ok {
			continue
		}
		if name, ok := customName(p); ok {
			if _, ok := cfg.Probe(name); !ok {
				errs = append(errs, fmt.Errorf("predicate %q references a probe that is not configured", p))
			}
			continue
		}
		errs = append(errs, fmt.Errorf("unknown predicate %q", p))
	}
	return errors.Join(errs...)
}

// cond is a level-agnostic view of one tree node. The API needs a distinct Go
// type per depth (see v1.RepoCondition); normalising them here keeps a single
// evaluator.
type cond struct {
	allOf, anyOf []cond
	not          *cond
	predicate    *v1.RepoPredicate
}

func node(c v1.RepoCondition) cond {
	return cond{allOf: mapNodes(c.AllOf, nodeL2), anyOf: mapNodes(c.AnyOf, nodeL2), not: ptrNode(c.Not, nodeL2), predicate: c.Predicate}
}

func nodeL2(c v1.RepoConditionL2) cond {
	return cond{allOf: mapNodes(c.AllOf, nodeL3), anyOf: mapNodes(c.AnyOf, nodeL3), not: ptrNode(c.Not, nodeL3), predicate: c.Predicate}
}

func nodeL3(c v1.RepoConditionL3) cond {
	return cond{allOf: mapNodes(c.AllOf, nodeL4), anyOf: mapNodes(c.AnyOf, nodeL4), not: ptrNode(c.Not, nodeL4), predicate: c.Predicate}
}

func nodeL4(c v1.RepoConditionL4) cond {
	out := cond{predicate: c.Predicate}
	if c.Not != nil {
		out.not = &cond{predicate: c.Not}
	}
	return out
}

func mapNodes[T any](in []T, fn func(T) cond) []cond {
	if len(in) == 0 {
		return nil
	}
	out := make([]cond, len(in))
	for i := range in {
		out[i] = fn(in[i])
	}
	return out
}

func ptrNode[T any](in *T, fn func(T) cond) *cond {
	if in == nil {
		return nil
	}
	return new(fn(*in))
}

// branches counts how many of the mutually exclusive branches are set.
func (c cond) branches() int {
	n := 0
	for _, set := range []bool{len(c.allOf) > 0, len(c.anyOf) > 0, c.not != nil, c.predicate != nil} {
		if set {
			n++
		}
	}
	return n
}

func eval(c cond, f facts.RepoFacts) bool {
	if c.branches() != 1 {
		return false // malformed; admission rejects this
	}
	switch {
	case len(c.allOf) > 0:
		return !slices.ContainsFunc(c.allOf, func(x cond) bool { return !eval(x, f) })
	case len(c.anyOf) > 0:
		return slices.ContainsFunc(c.anyOf, func(x cond) bool { return eval(x, f) })
	case c.not != nil:
		return !eval(*c.not, f)
	default:
		return evalPredicate(c.predicate, f)
	}
}

func walk(c cond, visit func(v1.RepoPredicate)) {
	if c.predicate != nil {
		visit(*c.predicate)
	}
	for _, x := range c.allOf {
		walk(x, visit)
	}
	for _, x := range c.anyOf {
		walk(x, visit)
	}
	if c.not != nil {
		walk(*c.not, visit)
	}
}
