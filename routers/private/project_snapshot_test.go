// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingSnapshotter struct{ n int }

func (c *countingSnapshotter) CreateSnapshot(context.Context, string) (repostorage.Snapshot, error) {
	c.n++
	return repostorage.Snapshot{ID: fmt.Sprintf("snap-%d", c.n), Created: time.Now()}, nil
}

func (c *countingSnapshotter) ListSnapshots(context.Context, string) ([]repostorage.Snapshot, error) {
	return nil, nil
}
func (c *countingSnapshotter) DeleteSnapshot(context.Context, string, string) error { return nil }
func (c *countingSnapshotter) SnapshotPath(share, id string) string                 { return share + "/" + id }

func TestProjectSnapshotTakePauseWrites(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	f := &countingSnapshotter{}
	defer test.MockVariableValue(&repostorage.GetSnapshotter, func() repostorage.Snapshotter { return f })()
	defer test.MockVariableValue(&setting.Backups.ProjectSnapshotWritePause, 200*time.Millisecond)()
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	group, err := repo_model.CreateRepoGroup(db.DefaultContext, org, "paused", "")
	require.NoError(t, err)
	repo := &repo_model.Repository{
		OwnerID: org.ID, OwnerName: org.Name, Name: "one", LowerName: "one", GroupID: group.ID, GroupName: group.Name,
		StorageShare: group.StorageShare(), StorageFolder: "one.git",
	}
	require.NoError(t, db.Insert(db.DefaultContext, repo))

	take := func(pause bool) (int, string) {
		ctx, resp := contexttest.MockPrivateContext(t, "/")
		body, err := json.Marshal(private.ProjectSnapshotParams{Action: "take", Doer: "user1", ProjectID: group.ID, PauseWrites: pause})
		require.NoError(t, err)
		ctx.Req.Body = io.NopCloser(bytes.NewReader(body))
		ProjectSnapshot(ctx)
		return resp.Code, resp.Body.String()
	}

	code, body := take(false)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "Took snapshot")
	assert.NotContains(t, body, "writes paused", "crash-consistent unless asked")

	code, body = take(true)
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "1 repositories, writes paused")

	// a change that runs past the wait: refused, no snapshot taken
	_, release, err := repo_module.LockWrite(context.Background(), repo)
	require.NoError(t, err)
	defer release()
	code, body = take(true)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, body, "the writes couldn't be paused in time")
	assert.Equal(t, 2, f.n)
}
