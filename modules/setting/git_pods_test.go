// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"strings"
	"testing"

	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadGitPodsVolumes(t *testing.T) {
	defer test.MockVariableValue(&GitPods, GitPods)()
	load := func(provider, extra string) error {
		defer test.MockVariableValue(&RepoStorage.Provider, provider)()
		cfg, err := NewConfigProviderFromData("[git_pods]\nENABLED = true\nIMAGE = img\nMAIN_URL = http://gitdepo/\nTOKEN_KEY = " +
			strings.Repeat("k", 32) + "\n" + extra)
		require.NoError(t, err)
		return loadGitPodsFrom(cfg)
	}
	require.NoError(t, load("local", "STORAGE_CLASS = gitdepo-shares"))
	require.NoError(t, load("local", "PERSISTENT_VOLUMES = true"))
	assert.True(t, GitPods.PersistentVolumes)
	require.NoError(t, load("azure", "PERSISTENT_VOLUMES = true"))
	require.ErrorContains(t, load("local", ""), "either STORAGE_CLASS or PERSISTENT_VOLUMES")
	require.ErrorContains(t, load("local", "STORAGE_CLASS = c\nPERSISTENT_VOLUMES = true"), "either STORAGE_CLASS or PERSISTENT_VOLUMES")
	require.ErrorContains(t, load("azure", "STORAGE_CLASS = gitdepo-shares"), "needs PERSISTENT_VOLUMES = true")
	require.NoError(t, load("local", "PERSISTENT_VOLUMES = true\nINSTANCE = a234567890123456"))
	require.ErrorContains(t, load("local", "PERSISTENT_VOLUMES = true\nINSTANCE = a2345678901234567"), "at most 16")
	require.ErrorContains(t, load("local", "PERSISTENT_VOLUMES = true\nINSTANCE = 1gitdepo"), "starting with a letter")
	require.NoError(t, load("local", "PERSISTENT_VOLUMES = true\nRESOURCES = {\"limits\": {\"memory\": \"1Gi\"}}"))
	assert.Equal(t, map[string]map[string]string{"limits": {"memory": "1Gi"}}, GitPods.Resources)
	require.ErrorContains(t, load("local", "PERSISTENT_VOLUMES = true\nRESOURCES = 1Gi"), "RESOURCES must be JSON")
}
