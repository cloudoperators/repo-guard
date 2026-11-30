// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// RulesetEnforcement represents the enforcement mode of a ruleset.
// +kubebuilder:validation:Enum=disabled;active;evaluate
type RulesetEnforcement string

const (
	RulesetEnforcementDisabled RulesetEnforcement = "disabled"
	RulesetEnforcementActive   RulesetEnforcement = "active"
	RulesetEnforcementEvaluate RulesetEnforcement = "evaluate"
)

// RulesetTarget is the target of a ruleset (branch, tag, push, repository).
// +kubebuilder:validation:Enum=branch;tag;push;repository
type RulesetTarget string

const (
	RulesetTargetBranch     RulesetTarget = "branch"
	RulesetTargetTag        RulesetTarget = "tag"
	RulesetTargetPush       RulesetTarget = "push"
	RulesetTargetRepository RulesetTarget = "repository"
)

// BypassActorType is the type of bypass actor.
// +kubebuilder:validation:Enum=Integration;OrganizationAdmin;RepositoryRole;Team;DeployKey
type BypassActorType string

const (
	BypassActorTypeIntegration       BypassActorType = "Integration"
	BypassActorTypeOrganizationAdmin BypassActorType = "OrganizationAdmin"
	BypassActorTypeRepositoryRole    BypassActorType = "RepositoryRole"
	BypassActorTypeTeam              BypassActorType = "Team"
	BypassActorTypeDeployKey         BypassActorType = "DeployKey"
)

// BypassMode is the mode of a bypass actor.
// +kubebuilder:validation:Enum=always;pull_request
type BypassMode string

const (
	BypassModeAlways      BypassMode = "always"
	BypassModePullRequest BypassMode = "pull_request"
)

// BypassActor defines an actor that can bypass a ruleset.
type BypassActor struct {
	// ActorID is the GitHub numeric ID of the team or app. Omit (or set 0) for DeployKey.
	// +optional
	ActorID int64 `json:"actorId,omitzero"`
	// ActorType is the type of the bypass actor.
	ActorType BypassActorType `json:"actorType"`
	// BypassMode defines when the bypass is permitted.
	BypassMode BypassMode `json:"bypassMode"`
}

// RulesetRefCondition filters which refs (branches/tags) the ruleset applies to.
type RulesetRefCondition struct {
	// Include is a list of ref patterns to include (e.g. "~DEFAULT_BRANCH", "refs/heads/main").
	// +listType=set
	// +optional
	Include []string `json:"include,omitempty"`
	// Exclude is a list of ref patterns to exclude.
	// +listType=set
	// +optional
	Exclude []string `json:"exclude,omitempty"`
}

// RulesetRepositoryNameCondition filters which repositories the ruleset applies to.
type RulesetRepositoryNameCondition struct {
	// Include is a list of repository name patterns to include. Use "~ALL" for all repositories.
	// +listType=set
	// +optional
	Include []string `json:"include,omitempty"`
	// Exclude is a list of repository name patterns to exclude.
	// +listType=set
	// +optional
	Exclude []string `json:"exclude,omitempty"`
	// Protected prevents matching repositories from being renamed (it does not restrict matching to already-protected repositories).
	// +optional
	Protected *bool `json:"protected,omitempty"`
}

// RulesetConditions defines which refs and repositories a ruleset applies to.
type RulesetConditions struct {
	// RefName filters which branches or tags the ruleset targets.
	// +optional
	RefName *RulesetRefCondition `json:"refName,omitempty"`
	// RepositoryName filters which repositories in the organization the ruleset applies to.
	// +optional
	RepositoryName *RulesetRepositoryNameCondition `json:"repositoryName,omitempty"`
}

// PullRequestRuleParameters defines required PR review parameters.
type PullRequestRuleParameters struct {
	// DismissStaleReviewsOnPush dismisses approvals when new commits are pushed.
	DismissStaleReviewsOnPush bool `json:"dismissStaleReviewsOnPush"`
	// RequireCodeOwnerReview requires a code owner to approve the PR.
	RequireCodeOwnerReview bool `json:"requireCodeOwnerReview"`
	// RequireLastPushApproval requires approval of the most recent push.
	RequireLastPushApproval bool `json:"requireLastPushApproval"`
	// RequiredApprovingReviewCount is the number of required approvals.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	RequiredApprovingReviewCount int `json:"requiredApprovingReviewCount"`
	// RequiredReviewThreadResolution requires all review threads to be resolved.
	RequiredReviewThreadResolution bool `json:"requiredReviewThreadResolution"`
}

// RulesetRules defines the set of rules enforced by this ruleset.
type RulesetRules struct {
	// Creation prevents creating matching refs.
	// +optional
	Creation *bool `json:"creation,omitempty"`
	// Update prevents updating matching refs.
	// +optional
	Update *bool `json:"update,omitempty"`
	// Deletion prevents deleting matching refs.
	// +optional
	Deletion *bool `json:"deletion,omitempty"`
	// RequiredLinearHistory prevents merge commits on matching refs.
	// +optional
	RequiredLinearHistory *bool `json:"requiredLinearHistory,omitempty"`
	// RequiredSignatures requires signed commits on matching refs.
	// +optional
	RequiredSignatures *bool `json:"requiredSignatures,omitempty"`
	// NonFastForward prevents force pushes to matching refs.
	// +optional
	NonFastForward *bool `json:"nonFastForward,omitempty"`
	// PullRequest enables pull request rules with the given parameters.
	// +optional
	PullRequest *PullRequestRuleParameters `json:"pullRequest,omitempty"`
}

// RepoPredicate is a leaf predicate in a repository selector: a named, read-only
// fact about a repository that the controller gathers and evaluates. The enum is
// the single source of truth for the accepted names; it mirrors the predicate
// keys in internal/reposelect. Adding a signal means adding one enum value here
// and one case in the evaluator.
// +kubebuilder:validation:Enum=is_code;archived;has_dep_updater;secret_scanning;ghas_enabled;hyperspace_review;codeql
type RepoPredicate string

// RepoConditionL4 is the DEEPEST level (leaf) of a repository-selector predicate
// tree: a predicate, or a negated predicate, only — it has no allOf/anyOf, so the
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
	AllOf []RepoConditionL4 `json:"allOf,omitempty"`
	// AnyOf matches when at least one nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AnyOf []RepoConditionL4 `json:"anyOf,omitempty"`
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
	AllOf []RepoConditionL3 `json:"allOf,omitempty"`
	// AnyOf matches when at least one nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AnyOf []RepoConditionL3 `json:"anyOf,omitempty"`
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
// Depth is capped at 4 ON PURPOSE. CRDs are validated by the Kubernetes API
// server with structural OpenAPI v3 schemas, which must be a finite acyclic
// tree. A self-referential Go type (RepoCondition referencing RepoCondition)
// makes controller-gen emit a cyclic $ref that the API server rejects at install
// time, so each level is a distinct type referencing the next-deeper one and the
// graph terminates at the L4 leaf. Four levels comfortably cover current policies
// (nesting depth <=3). To allow deeper trees, insert one more level type between
// here and RepoConditionL4 (and extend the evaluator in internal/reposelect to
// match). Do NOT make any of these types self-referential.
//
// Exactly one of allOf/anyOf/not/predicate must be set on each node.
// +kubebuilder:validation:XValidation:rule="[has(self.allOf),has(self.anyOf),has(self.not),has(self.predicate)].filter(x,x).size()==1",message="set exactly one of allOf/anyOf/not/predicate"
type RepoCondition struct {
	// AllOf matches when every nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AllOf []RepoConditionL2 `json:"allOf,omitempty"`
	// AnyOf matches when at least one nested condition matches.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	AnyOf []RepoConditionL2 `json:"anyOf,omitempty"`
	// Not negates the nested condition (full subtree negation).
	// +optional
	Not *RepoConditionL2 `json:"not,omitempty"`
	// Predicate names a single repository fact to test.
	// +optional
	Predicate *RepoPredicate `json:"predicate,omitempty"`
}

// RepositorySelector opts a ruleset into fact-based repository targeting. When
// set, the controller gathers per-repository facts for the organization,
// evaluates Match against each repository, and computes the ruleset's
// repository_name include list itself — replacing the static
// conditions.repositoryName.include (which must then be empty; the two are
// mutually exclusive and admission rejects setting both).
type RepositorySelector struct {
	// Match is the predicate tree a repository must satisfy to be included.
	Match RepoCondition `json:"match"`
	// Exclude lists repository names that are NEVER included, even via the
	// fail-safe fallback for repositories that could not be classified.
	// +listType=set
	// +kubebuilder:validation:MaxItems=2000
	// +optional
	Exclude []string `json:"exclude,omitempty"`
	// MaxTargets guards the computed include-list size: if the match set exceeds
	// it the controller refuses to write (rather than silently truncate policy).
	// 0 uses the controller default (1500).
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxTargets int `json:"maxTargets,omitempty"`
	// DropThresholdPercent guards against an over-large removal: if a recompute
	// would drop more than this percentage of the current include list the
	// controller refuses to write unless forced. 0 uses the controller default (20).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	DropThresholdPercent int `json:"dropThresholdPercent,omitempty"`
}

// GithubOrganizationRulesetSpec defines the desired state of GithubOrganizationRuleset.
// +kubebuilder:validation:XValidation:rule="self.github == oldSelf.github",message="github is immutable"
// +kubebuilder:validation:XValidation:rule="self.organization == oldSelf.organization",message="organization is immutable"
// +kubebuilder:validation:XValidation:rule="!(has(self.repositorySelector) && has(self.conditions) && has(self.conditions.repositoryName) && has(self.conditions.repositoryName.include) && self.conditions.repositoryName.include.size() > 0)",message="repositorySelector and a static conditions.repositoryName.include are mutually exclusive; set one or the other"
type GithubOrganizationRulesetSpec struct {
	// Github references the Github CR that holds the GitHub App credentials.
	Github string `json:"github"`
	// Organization is the GitHub organization to manage the ruleset in.
	Organization string `json:"organization"`
	// Name is the human-readable name of the ruleset in GitHub.
	// If a ruleset with this name already exists in GitHub it will be adopted.
	Name string `json:"name"`
	// Target is the kind of resource the ruleset applies to.
	// +kubebuilder:default=branch
	// +optional
	Target RulesetTarget `json:"target,omitempty"`
	// Enforcement controls whether the ruleset is active, in evaluate mode, or disabled.
	// +kubebuilder:default=active
	Enforcement RulesetEnforcement `json:"enforcement"`
	// BypassActors is the list of actors that may bypass this ruleset.
	// +listType=atomic
	// +optional
	BypassActors []BypassActor `json:"bypassActors,omitempty"`
	// Conditions narrows which refs and repositories this ruleset applies to.
	// +optional
	Conditions *RulesetConditions `json:"conditions,omitempty"`
	// Rules defines the actual enforcement rules.
	// +optional
	Rules *RulesetRules `json:"rules,omitempty"`
	// RepositorySelector opts this ruleset into fact-based repository targeting.
	// When set, the controller computes conditions.repositoryName.include from
	// gathered repository facts instead of a static list. Mutually exclusive with
	// a non-empty conditions.repositoryName.include (rejected at admission).
	//
	// Fact gathering requires the GitHub App installation to have read access to:
	// repository Metadata, Contents (dependency-updater / Hyperspace / CodeQL
	// workflow probes), Code scanning alerts (CodeQL analyses), and
	// Administration or security_and_analysis visibility (GHAS / secret scanning).
	// +optional
	RepositorySelector *RepositorySelector `json:"repositorySelector,omitempty"`
}

// GithubOrganizationRulesetState is the reconciliation state of the ruleset.
type GithubOrganizationRulesetState string

const (
	GithubOrganizationRulesetStatePending GithubOrganizationRulesetState = "Pending"
	GithubOrganizationRulesetStateReady   GithubOrganizationRulesetState = "Ready"
	GithubOrganizationRulesetStateFailed  GithubOrganizationRulesetState = "Failed"
)

// GithubOrganizationRulesetStatus defines the observed state of GithubOrganizationRuleset.
type GithubOrganizationRulesetStatus struct {
	// RulesetID is the numeric GitHub ID of the managed ruleset, set once created or adopted.
	// +optional
	RulesetID *int64 `json:"rulesetId,omitempty"`
	// InstallationID is the GitHub App installation ID, persisted so the deletion
	// path does not depend on the GithubOrganization CR still being present.
	// +optional
	InstallationID *int64 `json:"installationId,omitempty"`
	// ObservedGeneration is the .metadata.generation of the spec that was last successfully reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// State is the current reconciliation state.
	// +optional
	State GithubOrganizationRulesetState `json:"state,omitempty"`
	// Message holds a human-readable description of the last reconciliation result.
	// +optional
	Message string `json:"message,omitempty"`
	// Conditions holds standard Kubernetes condition objects.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// LastSyncTime is the time of the most recent successful reconcile attempt.
	// Used by TTL-based requeue scheduling; updated on every Ready or dryRun result.
	// +optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`
	// MatchedRepositoryCount is the number of repositories the selector included
	// on the last reconcile. Only set when spec.repositorySelector is configured.
	// +optional
	MatchedRepositoryCount *int `json:"matchedRepositoryCount,omitempty"`
	// UndeterminedRepositoryCount is the number of repositories that could not be
	// classified on the last fact scan (fail-safe fallback applied). Only set when
	// spec.repositorySelector is configured.
	// +optional
	UndeterminedRepositoryCount *int `json:"undeterminedRepositoryCount,omitempty"`
	// LastFactScanTime is the time repository facts were last gathered live (as
	// opposed to served from the in-memory cache). Only set when
	// spec.repositorySelector is configured.
	// +optional
	LastFactScanTime *metav1.Time `json:"lastFactScanTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Github",type="string",JSONPath=".spec.github"
// +kubebuilder:printcolumn:name="Organization",type="string",JSONPath=".spec.organization"
// +kubebuilder:printcolumn:name="Name",type="string",JSONPath=".spec.name"
// +kubebuilder:printcolumn:name="Enforcement",type="string",JSONPath=".spec.enforcement"
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="RulesetID",type="integer",JSONPath=".status.rulesetId"

// GithubOrganizationRuleset is the Schema for the githuborganizationrulesets API.
type GithubOrganizationRuleset struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   GithubOrganizationRulesetSpec   `json:"spec,omitempty"`
	Status GithubOrganizationRulesetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// GithubOrganizationRulesetList contains a list of GithubOrganizationRuleset.
type GithubOrganizationRulesetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GithubOrganizationRuleset `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(GroupVersion, &GithubOrganizationRuleset{}, &GithubOrganizationRulesetList{})
		return nil
	})
}
