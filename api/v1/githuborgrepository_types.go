// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// GithubOrgRepositoryScanState is the outcome of the most recent fact scan of
// one repository.
// +kubebuilder:validation:Enum=Pending;Ready;Undetermined
type GithubOrgRepositoryScanState string

const (
	// GithubOrgRepositoryScanStatePending: the repository has not been scanned yet.
	GithubOrgRepositoryScanStatePending GithubOrgRepositoryScanState = "Pending"
	// GithubOrgRepositoryScanStateReady: every probe succeeded; status.facts is authoritative.
	GithubOrgRepositoryScanStateReady GithubOrgRepositoryScanState = "Ready"
	// GithubOrgRepositoryScanStateUndetermined: at least one probe failed with
	// something other than a 404. status.facts keeps the previous values and
	// selectors must treat the repository fail-safe.
	GithubOrgRepositoryScanStateUndetermined GithubOrgRepositoryScanState = "Undetermined"
)

// GithubOrgRepositoryFacts are the gathered facts of a repository. Each field
// backs one RepoPredicate of GithubOrganizationRuleset.spec.repositorySelector.
type GithubOrgRepositoryFacts struct {
	// IsCode backs the is_code predicate.
	IsCode bool `json:"isCode"`
	// Archived backs the archived predicate.
	Archived bool `json:"archived"`
	// HasDepUpdater backs the has_dep_updater predicate.
	HasDepUpdater bool `json:"hasDepUpdater"`
	// SecretScanning backs the secret_scanning predicate.
	SecretScanning bool `json:"secretScanning"`
	// GHASEnabled backs the ghas_enabled predicate.
	GHASEnabled bool `json:"ghasEnabled"`
	// CodeQL backs the codeql predicate.
	CodeQL bool `json:"codeql"`
	// Custom holds configured probe results keyed by probe name; backs custom:<name>.
	// +optional
	Custom map[string]bool `json:"custom,omitzero"`
}

// GithubOrgRepositorySpec identifies a repository. It is written by the scanner.
// +kubebuilder:validation:XValidation:rule="self.github == oldSelf.github",message="github is immutable"
// +kubebuilder:validation:XValidation:rule="self.organization == oldSelf.organization",message="organization is immutable"
// +kubebuilder:validation:XValidation:rule="self.repositoryID == oldSelf.repositoryID",message="repositoryID is immutable"
type GithubOrgRepositorySpec struct {
	// Github is the name of the (main) Github CR the organization is managed with,
	// as referenced by GithubOrganizationRuleset.spec.github.
	// +kubebuilder:validation:MinLength=1
	Github string `json:"github"`
	// Organization is the GitHub organization that owns the repository.
	// +kubebuilder:validation:MinLength=1
	Organization string `json:"organization"`
	// Name is the real repository name on GitHub (without the org prefix). It
	// follows renames; the CR name does not.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// RepositoryID is GitHub's immutable numeric repository id.
	// +kubebuilder:validation:Minimum=1
	RepositoryID int64 `json:"repositoryID"`
}

// GithubOrgRepositoryStatus is the observed state of a GithubOrgRepository.
type GithubOrgRepositoryStatus struct {
	// State is the outcome of the most recent scan.
	// +optional
	State GithubOrgRepositoryScanState `json:"state,omitempty"`
	// Facts are the gathered facts. Only authoritative when State is Ready; on
	// Undetermined (or a rate-limited pass) the previous values are kept.
	// +optional
	Facts GithubOrgRepositoryFacts `json:"facts,omitzero"`
	// ScanGeneration is the scan pass (GithubOrgRepositoryScan generation) in
	// which this repository was last scanned.
	// +optional
	ScanGeneration int64 `json:"scanGeneration,omitempty"`
	// LastScanTime is when the repository was last scanned.
	// +optional
	LastScanTime *metav1.Time `json:"lastScanTime,omitempty"`
	// LastError is the probe error of an Undetermined scan.
	// +optional
	LastError string `json:"lastError,omitempty"`
}

// GithubOrgRepository holds the gathered facts of one GitHub repository. The
// repository fact scanner creates one per repository of every organization
// referenced by a GithubOrganizationRuleset with a repositorySelector; they are
// owned by the organization's GithubOrgRepositoryScan and garbage-collected
// with it.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Org",type="string",JSONPath=".spec.organization"
// +kubebuilder:printcolumn:name="Repository",type="string",JSONPath=".spec.name"
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="Scan Gen",type="integer",JSONPath=".status.scanGeneration"
// +kubebuilder:printcolumn:name="Last Scan",type="date",JSONPath=".status.lastScanTime"
type GithubOrgRepository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GithubOrgRepositorySpec `json:"spec,omitzero"`
	// +optional
	Status GithubOrgRepositoryStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// GithubOrgRepositoryList contains a list of GithubOrgRepository.
type GithubOrgRepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GithubOrgRepository `json:"items"`
}

// GithubOrgRepositoryScanSpec identifies the organization to scan.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type GithubOrgRepositoryScanSpec struct {
	// Github is the name of the (main) Github CR the organization is managed
	// with, as referenced by GithubOrganizationRuleset.spec.github. The scanner
	// itself uses the read-only Github CR mapped to it.
	// +kubebuilder:validation:MinLength=1
	Github string `json:"github"`
	// Organization is the GitHub organization to scan.
	// +kubebuilder:validation:MinLength=1
	Organization string `json:"organization"`
}

// GithubOrgRepositoryScanStatus tracks scan progress for one organization.
type GithubOrgRepositoryScanStatus struct {
	// ScannerGithub is the read-only Github CR used for scanning.
	// +optional
	ScannerGithub string `json:"scannerGithub,omitempty"`
	// InstallationID is the scanner App's installation id in the organization.
	// +optional
	InstallationID int64 `json:"installationID,omitempty"`
	// ScanGeneration is the last COMPLETED full scan pass. Every repository's
	// facts are at least this fresh. 0 until the first pass completes.
	// +optional
	ScanGeneration int64 `json:"scanGeneration,omitempty"`
	// CurrentGeneration is the pass in progress (ScanGeneration+1 while a pass
	// runs, equal to ScanGeneration when idle).
	// +optional
	CurrentGeneration int64 `json:"currentGeneration,omitempty"`
	// Repositories is the number of repositories found by the current pass.
	// +optional
	Repositories int `json:"repositories,omitempty"`
	// PendingRepositories is the number not yet scanned in the current pass.
	// +optional
	PendingRepositories int `json:"pendingRepositories,omitempty"`
	// UndeterminedRepositories is the number whose last scan was Undetermined.
	// +optional
	UndeterminedRepositories int `json:"undeterminedRepositories,omitempty"`
	// PassStartTime is when the current (or last) pass started.
	// +optional
	PassStartTime *metav1.Time `json:"passStartTime,omitempty"`
	// LastCompletedTime is when the last full pass completed.
	// +optional
	LastCompletedTime *metav1.Time `json:"lastCompletedTime,omitempty"`
	// RateLimitedUntil is set while scanning is paused by a GitHub rate limit.
	// +optional
	RateLimitedUntil *metav1.Time `json:"rateLimitedUntil,omitempty"`
	// Error is the last error that stopped scanning (configuration, listing, ...).
	// +optional
	Error string `json:"error,omitempty"`
}

// GithubOrgRepositoryScan tracks the repository fact scan of one organization.
// The scanner creates one per (github, organization) referenced by a
// GithubOrganizationRuleset with a repositorySelector, and deletes it (and
// with it all GithubOrgRepository CRs of the organization) once no such
// ruleset remains.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Github",type="string",JSONPath=".spec.github"
// +kubebuilder:printcolumn:name="Org",type="string",JSONPath=".spec.organization"
// +kubebuilder:printcolumn:name="Scan Gen",type="integer",JSONPath=".status.scanGeneration"
// +kubebuilder:printcolumn:name="Repos",type="integer",JSONPath=".status.repositories"
// +kubebuilder:printcolumn:name="Pending",type="integer",JSONPath=".status.pendingRepositories"
// +kubebuilder:printcolumn:name="Rate Limited Until",type="date",JSONPath=".status.rateLimitedUntil"
type GithubOrgRepositoryScan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GithubOrgRepositoryScanSpec `json:"spec,omitzero"`
	// +optional
	Status GithubOrgRepositoryScanStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// GithubOrgRepositoryScanList contains a list of GithubOrgRepositoryScan.
type GithubOrgRepositoryScanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GithubOrgRepositoryScan `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(GroupVersion,
			&GithubOrgRepository{}, &GithubOrgRepositoryList{},
			&GithubOrgRepositoryScan{}, &GithubOrgRepositoryScanList{},
		)
		return nil
	})
}
