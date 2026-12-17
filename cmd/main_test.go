// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoScannerOptions(t *testing.T) {
	opts, err := repoScannerOptions(" com=com-scanner, wdf = wdf-scanner ,", 10, time.Hour, "")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"com": "com-scanner", "wdf": "wdf-scanner"}, opts.ScannerGithubs)
	assert.Equal(t, 10, opts.ChunkSize)
	assert.NotEmpty(t, opts.Facts.NonCodeLanguages, "defaults when no facts config is given")

	for name, githubs := range map[string]string{
		"empty":        "",
		"no separator": "com",
		"empty side":   "com=",
		"same app":     "com=com",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := repoScannerOptions(githubs, 10, time.Hour, "")
			require.Error(t, err)
		})
	}

	_, err = repoScannerOptions("com=s", 0, time.Hour, "")
	require.Error(t, err)

	path := filepath.Join(t.TempDir(), "facts.yaml")
	require.NoError(t, os.WriteFile(path, []byte("probes: [{name: codeowners, path: .github/CODEOWNERS}]\n"), 0o600))
	opts, err = repoScannerOptions("com=s", 10, time.Hour, path)
	require.NoError(t, err)
	_, ok := opts.Facts.Probe("codeowners")
	assert.True(t, ok)

	require.NoError(t, os.WriteFile(path, []byte("probes: [{name: Bad}]\n"), 0o600))
	_, err = repoScannerOptions("com=s", 10, time.Hour, path)
	require.Error(t, err)
}
