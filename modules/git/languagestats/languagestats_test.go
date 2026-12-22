// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package languagestats

import (
	"context"
	"fmt"
	"os"
	"testing"

	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	gitHomePath, err := os.MkdirTemp(os.TempDir(), "git-home")
	if err == nil {
		setting.Git.HomePath = gitHomePath
		err = git.InitFull(context.Background())
	}
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Test failed: %v", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = util.RemoveAll(gitHomePath)
	os.Exit(code)
}

func TestGetLanguageStats(t *testing.T) {
	gitRepo, err := git.OpenRepository(t.Context(), "../tests/repos/language_stats_repo")
	require.NoError(t, err)

	defer gitRepo.Close()

	stats, err := GetLanguageStats(gitRepo, "8fee858da5796dfb37704761701bb8e800ad9ef3")
	require.NoError(t, err)

	assert.Equal(t, map[string]int64{
		"Python": 134,
		"Java":   112,
	}, stats)

	stats, err = GetLanguageStats(gitRepo, "95d3505f2db273e40be79f84416051ae85e9ea0d")
	require.NoError(t, err)

	assert.Equal(t, map[string]int64{
		"Cobra":  67,
		"Python": 67,
		"Java":   112,
	}, stats)

	stats, err = GetLanguageStats(gitRepo, "5684d0c8cfdfb17fcd59101826efc9ff54b80df4")
	require.NoError(t, err)

	assert.Equal(t, map[string]int64{
		"Cobra":    67,
		"Python":   67,
		"Markdown": 15,
		"Java":     112,
	}, stats)
}

func TestMergeLanguageStats(t *testing.T) {
	assert.Equal(t, map[string]int64{
		"PHP":    1,
		"python": 10,
		"JAVA":   700,
	}, mergeLanguageStats(map[string]int64{
		"PHP":    1,
		"python": 10,
		"Java":   100,
		"java":   200,
		"JAVA":   400,
	}))
}
