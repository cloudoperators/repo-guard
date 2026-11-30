// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// GithubOrgRepositoryScanState represents the outcome of the most recent fact
// scan for a repository. Ready means all probes succeeded and status.traits is
// authoritative. Undetermined means at least one probe failed transiently; the
// ruleset selector fail-safe-includes such repositories regardless of the
// predicate tree to avoid incorrectly excluding them. Failed is reserved for
// hard, non-transient probe failures (e.g. permanent permission denial).
//
// +kubebuilder:validation:Enum=Ready;Undetermined;Failed
type GithubOrgRepositoryScanState string

const (
	GithubOrgRepositoryScanStateReady        GithubOrgRepositoryScanState = "Ready"
	GithubOrgRepositoryScanStateUndetermined GithubOrgRepositoryScanState = "Undetermined"
	GithubOrgRepositoryScanStateFailed       GithubOrgRepositoryScanState = "Failed"
)

// GithubOrgRepositoryTraits holds the boolean security and tooling traits
// gathered from the GitHub API for a repository. Each field maps to one
// RepoPredicate value recognised by GithubOrganizationRuleset repositorySelector.
type GithubOrgRepositoryTraits struct {
	// IsCode is true when the repository's dominant language is a real
	// programming language (not Markdown, YAML, or similar config/doc
	// languages). Corresponds to the is_code predicate.
	IsCode bool `json:"isCode"`

	// Archived is true when the repository is archived on GitHub.
	// Corresponds to the archived predicate.
	Archived bool `json:"archived"`

	// HasDepUpdater is true when the repository has a Dependabot or Renovate
	// configuration file. Corresponds to the has_dep_updater predicate.
	HasDepUpdater bool `json:"hasDepUpdater"`

	// SecretScanningOn is true when GitHub secret scanning is enabled.
	// Corresponds to the secret_scanning predicate.
	SecretScanningOn bool `json:"secretScanningOn"`

	// GHASEnabled is true when GitHub Advanced Security is enabled.
	// Corresponds to the ghas_enabled predicate.
	GHASEnabled bool `json:"ghasEnabled"`

	// HyperspaceBot is true when the Hyperspace review bot is configured.
	// Corresponds to the hyperspace_review predicate.
	HyperspaceBot bool `json:"hyperspaceBot"`

	// CodeQLEnabled is true when CodeQL code scanning is configured (default
	// or advanced setup, or at least one analysis on record).
	// Corresponds to the codeql predicate.
	CodeQLEnabled bool `json:"codeqlEnabled"`
}

// GithubOrgRepositorySpec identifies the repository. Fields are immutable after
// creation — the controller uses them to derive the CR name and API endpoint.
type GithubOrgRepositorySpec struct {
	// GithubName is the name of the Github CR that owns the GitHub App
	// installation used to scan this repository.
	// +kubebuilder:validation:MinLength=1
	GithubName string `json:"githubName"`

	// Organization is the GitHub organization that owns the repository.
	// +kubebuilder:validation:MinLength=1
	Organization string `json:"organization"`

	// Name is the repository name (without the org prefix).
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// GithubOrgRepositoryStatus is the observed state of a GithubOrgRepository.
// Populated by the GithubOrgRepository controller after each fact scan.
type GithubOrgRepositoryStatus struct {
	// Traits holds the boolean security and tooling traits gathered from the
	// GitHub API. Only valid when ScanState is Ready.
	Traits GithubOrgRepositoryTraits `json:"traits,omitempty"`

	// ScanState is the outcome of the most recent fact scan.
	ScanState GithubOrgRepositoryScanState `json:"scanState,omitempty"`

	// LastScanTime is when the most recent fact scan completed.
	LastScanTime *metav1.Time `json:"lastScanTime,omitempty"`

	// LastError is the error message from the most recent failed or
	// undetermined scan. Empty when ScanState is Ready.
	LastError string `json:"lastError,omitempty"`
}

// GithubOrgRepository represents a single GitHub repository whose facts
// (security posture, tooling, language classification) have been gathered by
// the GithubOrgRepository controller. One CR is created per repository per
// GitHub organisation. GithubOrganizationRuleset controllers with a
// repositorySelector read from these CRs instead of calling the GitHub API
// directly, so facts are durable, inspectable, and decoupled from the ruleset
// reconcile cadence.
//
// CRs are owned by the GithubOrganization CR for their org and are
// garbage-collected automatically when that CR is deleted.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Github",type="string",JSONPath=".spec.githubName"
// +kubebuilder:printcolumn:name="Org",type="string",JSONPath=".spec.organization"
// +kubebuilder:printcolumn:name="Repo",type="string",JSONPath=".spec.name"
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.scanState"
// +kubebuilder:printcolumn:name="Last Scan",type="date",JSONPath=".status.lastScanTime"
type GithubOrgRepository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GithubOrgRepositorySpec   `json:"spec,omitempty"`
	Status GithubOrgRepositoryStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type GithubOrgRepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GithubOrgRepository `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(GroupVersion, &GithubOrgRepository{}, &GithubOrgRepositoryList{})
		return nil
	})
}
