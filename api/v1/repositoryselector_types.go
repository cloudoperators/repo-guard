// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package v1

// RepoPredicate is a leaf predicate in a repository selector: a named, read-only
// fact about a repository that is gathered and evaluated by internal/facts and
// internal/reposelect.
//
// Built-in predicates:
//
//	is_code          a real programming language dominates (non-code languages are configurable)
//	archived         the repository is archived
//	has_dep_updater  Dependabot or Renovate is configured
//	secret_scanning  GitHub secret scanning is enabled
//	ghas_enabled     GitHub Advanced Security is enabled
//	codeql           CodeQL code scanning is configured and has run
//
// Operator-configured probes ("file exists" / "JSON path equals value") are
// referenced as custom:<name>, where <name> is a DNS-label-style probe name. The
// admission rule only checks the shape of the reference; whether the named probe
// is actually configured is checked when the selector is evaluated.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=70
// +kubebuilder:validation:XValidation:rule="self in ['is_code', 'archived', 'has_dep_updater', 'secret_scanning', 'ghas_enabled', 'codeql'] || self.matches('^custom:[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$')",message="predicate must be one of is_code, archived, has_dep_updater, secret_scanning, ghas_enabled, codeql, or custom:<name> where <name> is a lowercase DNS label"
type RepoPredicate string

// Built-in repository predicates.
const (
	RepoPredicateIsCode         RepoPredicate = "is_code"
	RepoPredicateArchived       RepoPredicate = "archived"
	RepoPredicateHasDepUpdater  RepoPredicate = "has_dep_updater"
	RepoPredicateSecretScanning RepoPredicate = "secret_scanning"
	RepoPredicateGHASEnabled    RepoPredicate = "ghas_enabled"
	RepoPredicateCodeQL         RepoPredicate = "codeql"
)

// RepoPredicateCustomPrefix prefixes references to operator-configured probes.
const RepoPredicateCustomPrefix = "custom:"

// RepoConditionL4 is the DEEPEST level (leaf) of a repository-selector predicate
// tree: a predicate, or a negated predicate, only. It has no allOf/anyOf, so the
// type graph terminates here. See RepoCondition for why depth is a finite 4.
// +kubebuilder:validation:XValidation:rule="[has(self.not),has(self.predicate)].filter(x,x).size()==1",message="set exactly one of not/predicate"
type RepoConditionL4 struct {
	// Not negates the referenced predicate.
	// +optional
	Not *RepoPredicate `json:"not,omitempty"`
	// Predicate names a single repository fact to test.
	// +optional
	Predicate *RepoPredicate `json:"predicate,omitempty"`
}

// RepoConditionL3 is the third nesting level of a repository-selector predicate
// tree. Its allOf/anyOf/not reference the next-deeper level (L4). Exactly one of
// allOf/anyOf/not/predicate must be set. See RepoCondition for the depth rationale.
// +kubebuilder:validation:XValidation:rule="[has(self.allOf),has(self.anyOf),has(self.not),has(self.predicate)].filter(x,x).size()==1",message="set exactly one of allOf/anyOf/not/predicate"
type RepoConditionL3 struct {
	// AllOf matches when every nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AllOf []RepoConditionL4 `json:"allOf,omitzero"`
	// AnyOf matches when at least one nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AnyOf []RepoConditionL4 `json:"anyOf,omitzero"`
	// Not negates the nested condition (full subtree negation).
	// +optional
	Not *RepoConditionL4 `json:"not,omitempty"`
	// Predicate names a single repository fact to test.
	// +optional
	Predicate *RepoPredicate `json:"predicate,omitempty"`
}

// RepoConditionL2 is the second nesting level of a repository-selector predicate
// tree. Its allOf/anyOf/not reference the next-deeper level (L3). Exactly one of
// allOf/anyOf/not/predicate must be set. See RepoCondition for the depth rationale.
// +kubebuilder:validation:XValidation:rule="[has(self.allOf),has(self.anyOf),has(self.not),has(self.predicate)].filter(x,x).size()==1",message="set exactly one of allOf/anyOf/not/predicate"
type RepoConditionL2 struct {
	// AllOf matches when every nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AllOf []RepoConditionL3 `json:"allOf,omitzero"`
	// AnyOf matches when at least one nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AnyOf []RepoConditionL3 `json:"anyOf,omitzero"`
	// Not negates the nested condition (full subtree negation).
	// +optional
	Not *RepoConditionL3 `json:"not,omitempty"`
	// Predicate names a single repository fact to test.
	// +optional
	Predicate *RepoPredicate `json:"predicate,omitempty"`
}

// RepoCondition is the entry point of a repository-selector predicate tree
// (spec.repositorySelector.match) and the shallowest of FOUR nesting levels:
// RepoCondition -> RepoConditionL2 -> RepoConditionL3 -> RepoConditionL4 (leaf).
//
// Depth is capped at 4 on purpose. CRDs are validated by the API server with
// structural OpenAPI v3 schemas, which must be a finite acyclic tree. A
// self-referential Go type makes controller-gen emit a cyclic $ref that the API
// server rejects at install time, so each level is a distinct type referencing
// the next-deeper one and the graph terminates at the L4 leaf. To allow deeper
// trees, insert one more level type before RepoConditionL4 and extend the
// evaluator in internal/reposelect. Do NOT make any of these types
// self-referential.
//
// Exactly one of allOf/anyOf/not/predicate must be set on each node.
// +kubebuilder:validation:XValidation:rule="[has(self.allOf),has(self.anyOf),has(self.not),has(self.predicate)].filter(x,x).size()==1",message="set exactly one of allOf/anyOf/not/predicate"
type RepoCondition struct {
	// AllOf matches when every nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AllOf []RepoConditionL2 `json:"allOf,omitzero"`
	// AnyOf matches when at least one nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AnyOf []RepoConditionL2 `json:"anyOf,omitzero"`
	// Not negates the nested condition (full subtree negation).
	// +optional
	Not *RepoConditionL2 `json:"not,omitempty"`
	// Predicate names a single repository fact to test.
	// +optional
	Predicate *RepoPredicate `json:"predicate,omitempty"`
}

// RepositorySelector describes fact-based repository targeting for a ruleset.
// The ruleset targets every repository (include ["~ALL"]) and excludes the
// repositories whose gathered facts definitely do not satisfy Match, plus the
// names in Exclude. Repositories whose facts are undetermined or not gathered
// yet are never excluded. It replaces a static
// conditions.repositoryName.include list (the two are mutually exclusive).
type RepositorySelector struct {
	// Match is the predicate tree a repository must satisfy to be included.
	Match RepoCondition `json:"match"`
	// Exclude lists repository names that are always excluded, whatever their facts.
	// +listType=set
	// +kubebuilder:validation:MaxItems=2000
	// +optional
	Exclude []string `json:"exclude,omitzero"`
	// MaxExclusions caps the number of fact-based exclusions. If more
	// repositories would be excluded, nothing is written. Not bypassed by the
	// force label.
	// +kubebuilder:default=1000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2000
	// +optional
	MaxExclusions int `json:"maxExclusions,omitempty"`
	// MaxExclusionGrowthPercent is the ratchet on exclusion growth: if one
	// recompute would newly exclude more than this percentage of the
	// organization's repositories, nothing is written unless the ruleset
	// carries the repo-guard.cloudoperators.dev/forceRepositorySelection: "true"
	// label. Shrinking the exclusions (protecting more repositories) is never
	// limited.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxExclusionGrowthPercent *int `json:"maxExclusionGrowthPercent,omitempty"`
}
