// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"strings"
	"testing"
	"time"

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

func TestLoadGitPodsScale(t *testing.T) {
	defer test.MockVariableValue(&GitPods, GitPods)()
	load := func(extra string) error {
		cfg, err := NewConfigProviderFromData("[git_pods]\nENABLED = true\nIMAGE = img\nMAIN_URL = http://gitdepo/\nSTORAGE_CLASS = c\nTOKEN_KEY = " +
			strings.Repeat("k", 32) + "\n" + extra)
		require.NoError(t, err)
		return loadGitPodsFrom(cfg)
	}
	require.NoError(t, load(""))
	assert.Equal(t, 2*time.Hour, GitPods.IdleTimeout)
	assert.Equal(t, time.Minute, GitPods.WakeTimeout)
	assert.Zero(t, GitPods.AutoscaleMaxReplicas, "no autoscaler by default")
	assert.Equal(t, 4, GitPods.MaxOperations)
	require.NoError(t, load("IDLE_TIMEOUT = 0\nAUTOSCALE_MAX_REPLICAS = 5"))
	assert.Zero(t, GitPods.IdleTimeout)
	assert.Equal(t, 5, GitPods.AutoscaleMaxReplicas)
	// requests in flight touch their share about once a minute
	require.ErrorContains(t, load("IDLE_TIMEOUT = 5m"), "IDLE_TIMEOUT")
	require.ErrorContains(t, load("WAKE_TIMEOUT = 0"), "WAKE_TIMEOUT")
	require.ErrorContains(t, load("AUTOSCALE_MAX_REPLICAS = 1"), "AUTOSCALE_MAX_REPLICAS")
	require.ErrorContains(t, load("AUTOSCALE_MAX_REPLICAS = 4\nAUTOSCALE_CPU_PERCENT = 0"), "AUTOSCALE_CPU_PERCENT")
	require.NoError(t, load("MIN_REPLICAS = 2\nAUTOSCALE_MAX_REPLICAS = 4"))
	assert.Equal(t, 2, GitPods.MinReplicas)
	require.ErrorContains(t, load("MIN_REPLICAS = 0"), "MIN_REPLICAS")
	require.ErrorContains(t, load("MIN_REPLICAS = 3\nAUTOSCALE_MAX_REPLICAS = 2"), "at least MIN_REPLICAS")
	require.NoError(t, load("MAX_OPERATIONS = 16"))
	assert.Equal(t, 16, GitPods.MaxOperations)
	require.ErrorContains(t, load("MAX_OPERATIONS = 0"), "MAX_OPERATIONS")
}

func TestLoadGitPodsShareKinds(t *testing.T) {
	defer test.MockVariableValue(&GitPods, GitPods)()
	load := func(extra string) error {
		cfg, err := NewConfigProviderFromData("[git_pods]\nENABLED = true\nIMAGE = img\nMAIN_URL = http://gitdepo/\nSTORAGE_CLASS = c\nTOKEN_KEY = " +
			strings.Repeat("k", 32) + "\n" + extra)
		require.NoError(t, err)
		return loadGitPodsFrom(cfg)
	}
	require.NoError(t, load(""))
	assert.Equal(t, map[string]bool{GitPodShareProject: true}, GitPods.ShareKinds, "project shares only by default")
	assert.Equal(t, 15*time.Minute, GitPods.PersonalIdleTimeout)
	require.NoError(t, load("SHARE_KINDS = project, org_direct,personal\nPERSONAL_IDLE_TIMEOUT = 0"))
	assert.Equal(t, map[string]bool{GitPodShareProject: true, GitPodShareOrgDirect: true, GitPodSharePersonal: true}, GitPods.ShareKinds)
	assert.Zero(t, GitPods.PersonalIdleTimeout)
	require.NoError(t, load("SHARE_KINDS = personal"))
	assert.Equal(t, map[string]bool{GitPodSharePersonal: true}, GitPods.ShareKinds)
	require.ErrorContains(t, load("SHARE_KINDS = projects"), "unknown kind")
	require.ErrorContains(t, load("SHARE_KINDS ="), "at least one kind")
	require.ErrorContains(t, load("PERSONAL_IDLE_TIMEOUT = 5m"), "PERSONAL_IDLE_TIMEOUT")
}
