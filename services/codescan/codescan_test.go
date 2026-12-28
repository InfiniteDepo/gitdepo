// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package codescan

import (
	"context"
	"strings"
	"testing"
	"time"

	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A state change waits for an upload of the repository on any instance, so an upload never reopens an alert from a
// state read before a dismissal.
func TestChangeWaitsForUpload(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			a := &codescan_model.Analysis{RepoID: repo.ID, ToolName: "lock-" + backend, Ref: "refs/heads/master", CommitSHA: "c1"}
			a.AnalysisKey = codescan_model.AnalysisKey(a.ToolName, a.Ref, "")
			require.NoError(t, db.WithTx(t.Context(), func(ctx context.Context) error {
				_, err := codescan_model.ApplyAnalysis(ctx, a, []*codescan_model.Finding{{RuleID: "r", Fingerprint: "f-" + backend, Level: "error"}})
				return err
			}))
			var alert codescan_model.Alert
			has, err := db.GetEngine(t.Context()).Where("repo_id = ? AND tool_name = ?", repo.ID, a.ToolName).Get(&alert)
			require.NoError(t, err)
			require.True(t, has)

			release := globallocktest.Hold(t, globallocktest.OtherHolder(t, backend), "code_scanning_1")
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, err = Dismiss(ctx, repo, doer, alert.Index, "wont_fix", "")
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Equal(t, codescan_model.StateOpen, unittest.AssertExistsAndLoadBean(t, &codescan_model.Alert{ID: alert.ID}).State)

			release()
			_, err = Dismiss(t.Context(), repo, doer, alert.Index, "wont_fix", "")
			require.NoError(t, err)
			assert.Equal(t, codescan_model.StateDismissed, unittest.AssertExistsAndLoadBean(t, &codescan_model.Alert{ID: alert.ID}).State)
		})
	}
}

// A ref that is not valid UTF-8 or holds control characters is refused before anything else is looked at.
func TestUploadRefusesRefText(t *testing.T) {
	for _, ref := range []string{"refs/heads/\xff", "refs/heads/a\xc3", "refs/heads/a\x00b", "refs/heads/a\x01", "refs/tags/v\u0085", "refs/heads/a\nb", "refs/heads/\x7f"} {
		assert.False(t, ValidRef(ref), "%q", ref)
		_, err := Upload(t.Context(), nil, nil, UploadOptions{CommitSHA: "1111111111111111111111111111111111111111", Ref: ref, SARIF: "!"})
		require.ErrorIs(t, err, util.ErrInvalidArgument, "%q", ref)
		require.ErrorContains(t, err, "ref must be", "%q", ref)
	}
	assert.False(t, ValidRef("refs/heads/"+strings.Repeat("a", 250)), "longer than the column")
	for _, ref := range []string{"refs/heads/main", "refs/heads/zweig-ä", "refs/tags/v1.0", "refs/pull/3/head"} {
		assert.True(t, ValidRef(ref), ref)
	}
}
