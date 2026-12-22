// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/cloudoperators/repo-guard/api/v1"
)

// The cache can hold the same number of repository CRs as the API server but
// different ones: a deleted repository still cached, its replacement not yet.
// The pass must not close until the API server shows nothing pending.
func TestScanChunkDoesNotCompleteOnAnEqualSizedStaleCache(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	const gen = 3
	scan := &v1.GithubOrgRepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "ns", UID: "scan-uid"},
		Spec:       v1.GithubOrgRepositoryScanSpec{Github: "gh", Organization: "org"},
		Status:     v1.GithubOrgRepositoryScanStatus{ScanGeneration: gen - 1, CurrentGeneration: gen, Repositories: 1, PendingRepositories: 1},
	}
	repo := func(name string, scanned int64) *v1.GithubOrgRepository {
		return &v1.GithubOrgRepository{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{repoScanLabelScanUID: "scan-uid"}},
			Spec:       v1.GithubOrgRepositorySpec{Github: "gh", Organization: "org", Name: name, RepositoryID: 1},
			Status:     v1.GithubOrgRepositoryStatus{State: v1.GithubOrgRepositoryScanStateReady, ScanGeneration: scanned},
		}
	}
	// Cache: the deleted repository, already handled in this pass. Server: its pending replacement.
	cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo("old", gen)).Build()
	server := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repo("new", 0)).Build()
	r := &GithubOrgRepositoryScanReconciler{Client: cache, APIReader: server}

	// Nothing is pending in the cache, so no GitHub client is needed.
	res, err := r.scanChunk(t.Context(), scan, nil, nil, RepoScannerOptions{ChunkSize: 10}.withDefaults(), logr.Discard())
	require.NoError(t, err)
	assert.Equal(t, int64(gen-1), scan.Status.ScanGeneration, "the pass must stay open")
	assert.Equal(t, 1, scan.Status.PendingRepositories)
	assert.Equal(t, time.Second, res.RequeueAfter)

	// Once the API server agrees, the pass completes with its counts.
	r.APIReader = cache
	_, err = r.scanChunk(t.Context(), scan, nil, nil, RepoScannerOptions{ChunkSize: 10}.withDefaults(), logr.Discard())
	require.NoError(t, err)
	assert.Equal(t, int64(gen), scan.Status.ScanGeneration)
	assert.Equal(t, 1, scan.Status.Repositories)
	assert.Zero(t, scan.Status.PendingRepositories)
}
