// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secretpurge

import (
	"fmt"
	"strings"
	"testing"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseObjects(t *testing.T) {
	repo := &repo_model.Repository{ObjectFormatName: "sha1"}
	id := strings.Repeat("ab", 20)
	got, err := ParseObjects(repo, []string{" " + strings.ToUpper(id) + " ", id})
	require.NoError(t, err)
	assert.Equal(t, []string{id}, got, "lowercased, without duplicates")

	for _, bad := range [][]string{nil, {}, {"abcd"}, {strings.Repeat("a", 64)}, {"--all"}, {strings.Repeat("g", 40)}} {
		_, err := ParseObjects(repo, bad)
		require.ErrorIs(t, err, util.ErrInvalidArgument, "%v", bad)
	}

	tooMany := make([]string, MaxObjects+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("%040x", i)
	}
	_, err = ParseObjects(repo, tooMany)
	assert.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestIsTrialRef(t *testing.T) {
	assert.True(t, isTrialRef("refs/heads/merge-queue/main/12"))
	assert.True(t, isTrialRef("refs/pull/3/merge"))
	assert.False(t, isTrialRef("refs/pull/3/head"))
	assert.False(t, isTrialRef("refs/heads/main"))
	assert.False(t, isTrialRef("refs/heads/merge-queue-notes"))
}
