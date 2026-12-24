// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/repobundle"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// azuriteKey is Azurite's published development account key; the off-cluster settings refuse any key, so the test
// opens the store directly.
const azuriteKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

// mockOffCluster points the off-cluster bundle store at a new Azurite container.
func mockOffCluster(t *testing.T) *storage.AzureBlobStorage {
	t.Helper()
	endpoint := os.Getenv("TEST_AZURITE_URL")
	if endpoint == "" {
		// CI starts Azurite for these tests (.github/ci/job.sh): there, a missing emulator is a failure, not a skip
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("TEST_AZURITE_URL not set in CI")
		}
		t.Skip("TEST_AZURITE_URL not set")
	}
	off, err := storage.NewBackupsOffCluster(t.Context(), &setting.Storage{
		Type: setting.AzureBlobStorageType,
		AzureBlobConfig: setting.AzureBlobStorageConfig{
			Endpoint: "http://" + endpoint + "/devstoreaccount1/", AccountName: "devstoreaccount1", AccountKey: azuriteKey,
			Container: fmt.Sprintf("offcluster-%d", time.Now().UnixNano()),
		},
	}, true) // Azurite has no immutability
	require.NoError(t, err)
	t.Cleanup(test.MockVariableValue(&repobundle.OffClusterStore, func() *storage.AzureBlobStorage { return off }))
	t.Cleanup(test.MockVariableValue(&setting.Backups.OffCluster.RetentionWeeks, 6))
	return off
}

func readOffCluster(t *testing.T, off *storage.AzureBlobStorage, path string) []byte {
	t.Helper()
	obj, err := off.Open(path)
	require.NoError(t, err)
	defer obj.Close()
	data, err := io.ReadAll(obj)
	require.NoError(t, err)
	return data
}

// newCommitBranch points branch at a new commit, so the next bundle has an object to hold.
func newCommitBranch(t *testing.T, repoPath, branch string) {
	t.Helper()
	gitIn(t, repoPath, "branch", "-f", branch, gitIn(t, repoPath, "commit-tree", "-p", "master", "-m", branch, "master^{tree}"))
}

func TestRepoBundleOffCluster(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	mockBackups(t)
	off := mockOffCluster(t)
	defer test.MockVariableValue(&setting.Backups.RetentionWeeks, 2)()
	defer timeutil.MockUnset()
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	start := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	timeutil.MockSet(start)

	full, err := repobundle.Export(db.DefaultContext, repo)
	require.NoError(t, err)
	busy, err := repobundle.CopyOffCluster(ctx, full.ID)
	require.NoError(t, err)
	require.False(t, busy)
	full = unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: full.ID})
	assert.Equal(t, timeutil.TimeStamp(start.Unix()), full.OffClusterUnix)
	assert.Equal(t, timeutil.TimeStamp(start.Add(6*7*24*time.Hour).Unix()), full.OffClusterUntil)
	sum := sha256.Sum256(readOffCluster(t, off, full.Path))
	assert.Equal(t, full.SHA256, hex.EncodeToString(sum[:]))

	t.Run("busy while another instance copies it", func(t *testing.T) {
		timeutil.MockSet(start.Add(24 * time.Hour))
		newCommitBranch(t, repo.RepoPath(), "offcluster-busy")
		b, err := repobundle.Export(db.DefaultContext, repo)
		require.NoError(t, err)
		ok, _, release, err := globallock.TryLock(t.Context(), fmt.Sprintf("repo_bundle_offcluster_%d", b.ID))
		require.NoError(t, err)
		require.True(t, ok)
		busy, err := repobundle.CopyOffCluster(ctx, b.ID)
		release()
		require.NoError(t, err)
		assert.True(t, busy)
		unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: b.ID, OffClusterUnix: 0})
	})

	t.Run("a failed copy is recorded and shown", func(t *testing.T) {
		timeutil.MockSet(start.Add(2 * 24 * time.Hour))
		newCommitBranch(t, repo.RepoPath(), "offcluster-failed")
		b, err := repobundle.Export(db.DefaultContext, repo)
		require.NoError(t, err)
		require.NotEmpty(t, b.Path)
		require.NoError(t, storage.Backups.Delete(b.Path))
		_, err = repobundle.CopyOffCluster(ctx, b.ID)
		require.ErrorContains(t, err, "local file is gone")
		b = unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: b.ID})
		assert.Zero(t, b.OffClusterUnix)
		assert.Equal(t, 1, b.OffClusterAttempts)
		assert.Equal(t, "local", b.OffClusterError, "only the reason code is stored")
		e := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.bundle.offcluster_copy_failed", RepoID: repo.ID})
		assert.Equal(t, audit_model.ResultFailure, e.Result)
		assert.Contains(t, e.Data, fmt.Sprintf(`"bundle_id":%d`, b.ID))
		assert.Contains(t, e.Data, `"reason":"local"`)

		session := loginUser(t, admin.Name)
		resp := session.MakeRequest(t, NewRequest(t, "GET", "/admin"), http.StatusOK)
		assert.Contains(t, resp.Body.String(), fmt.Sprintf("Bundle %d of %s, 1 attempts, reason: local", b.ID, repo.FullName()))

		// the row stays without a file, so no later restore reaches it; drop it for the next subtests
		_, err = db.GetEngine(db.DefaultContext).ID(b.ID).Delete(new(repo_model.RepoBundle))
		require.NoError(t, err)
	})

	t.Run("restore reads the copy when the local file is gone", func(t *testing.T) {
		require.NoError(t, storage.Backups.Delete(full.Path))
		restored, got, err := repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
			SourceRepoID: repo.ID, BundleID: full.ID, OwnerName: "user2", RepoName: "offcluster-restored",
		})
		require.NoError(t, err)
		assert.Equal(t, full.ID, got.ID)
		assert.Equal(t, full.Refs, bundleRefs(t, restored.RepoPath()))
	})

	t.Run("a damaged copy is refused", func(t *testing.T) {
		data := readOffCluster(t, off, full.Path)
		// a changed byte fails the checksum
		bad := bytes.Clone(data)
		bad[len(bad)-1] ^= 0xff
		_, err := off.Save(full.Path, bytes.NewReader(bad), int64(len(bad)))
		require.NoError(t, err)
		_, _, err = repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
			SourceRepoID: repo.ID, BundleID: full.ID, OwnerName: "user2", RepoName: "offcluster-bad",
		})
		require.True(t, repobundle.IsErrCorrupt(err), "%v", err)
		require.ErrorContains(t, err, "checksum")

		// a cut copy whose checksum matches the row fails git bundle verify
		cut := data[:len(data)/2]
		_, err = off.Save(full.Path, bytes.NewReader(cut), int64(len(cut)))
		require.NoError(t, err)
		cutSum := sha256.Sum256(cut)
		_, err = db.GetEngine(db.DefaultContext).ID(full.ID).
			Update(&repo_model.RepoBundle{SHA256: hex.EncodeToString(cutSum[:]), Size: int64(len(cut))})
		require.NoError(t, err)
		_, _, err = repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
			SourceRepoID: repo.ID, BundleID: full.ID, OwnerName: "user2", RepoName: "offcluster-cut",
		})
		require.True(t, repobundle.IsErrCorrupt(err), "%v", err)
		require.ErrorContains(t, err, "git bundle")
		unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: 2, LowerName: "offcluster-cut"})

		_, err = off.Save(full.Path, bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		_, err = db.GetEngine(db.DefaultContext).ID(full.ID).
			Update(&repo_model.RepoBundle{SHA256: full.SHA256, Size: full.Size})
		require.NoError(t, err)
	})
}

func TestRepoBundleOffClusterRetention(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	dir := mockBackups(t)
	off := mockOffCluster(t)
	defer test.MockVariableValue(&setting.Backups.RetentionWeeks, 2)()
	defer timeutil.MockUnset()
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	start := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour

	// a full bundle a week; week 1's isn't copied
	var fulls []*repo_model.RepoBundle
	for w := range 4 {
		timeutil.MockSet(start.Add(time.Duration(w) * week))
		gitIn(t, repo.RepoPath(), "branch", "-f", fmt.Sprintf("retention-%d", w), "master")
		b, err := repobundle.Export(db.DefaultContext, repo)
		require.NoError(t, err)
		require.True(t, b.IsFull())
		if w != 1 {
			_, err = repobundle.CopyOffCluster(ctx, b.ID)
			require.NoError(t, err)
		}
		fulls = append(fulls, b)
	}
	exists := func(path string) bool {
		_, err := off.Stat(path)
		return err == nil
	}

	// week 4, two weeks kept locally: week 0's local file goes and its row stays for the copy; week 1 has no copy yet,
	// so it stays local
	timeutil.MockSet(start.Add(4 * week))
	require.NoError(t, repobundle.DeleteExpired(db.DefaultContext))
	w0 := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: fulls[0].ID})
	assert.True(t, w0.LocalGone)
	assert.NoFileExists(t, dir+"/"+w0.Path)
	assert.True(t, exists(w0.Path))
	w1 := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: fulls[1].ID})
	assert.False(t, w1.LocalGone)
	assert.FileExists(t, dir+"/"+w1.Path)

	// once copied, the next run deletes week 1's local file too
	_, err := repobundle.CopyOffCluster(ctx, fulls[1].ID)
	require.NoError(t, err)
	require.NoError(t, repobundle.DeleteExpired(db.DefaultContext))
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: fulls[1].ID}).LocalGone)
	assert.NoFileExists(t, dir+"/"+w1.Path)

	// week 7: week 0's copy is past the six weeks kept off-cluster, but its immutability holds it until week 8
	_, err = db.GetEngine(db.DefaultContext).ID(fulls[0].ID).Cols("off_cluster_until").
		Update(&repo_model.RepoBundle{OffClusterUntil: timeutil.TimeStamp(start.Add(8 * week).Unix())})
	require.NoError(t, err)
	timeutil.MockSet(start.Add(7*week + time.Hour))
	require.NoError(t, repobundle.DeleteExpired(db.DefaultContext))
	unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: fulls[0].ID})
	assert.True(t, exists(w0.Path))
	unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{ID: fulls[1].ID})
	assert.False(t, exists(w1.Path))

	// week 8: the copies and rows of weeks 0 and 2 go (week 1's, copied in week 4 but written in week 1, went at
	// week 7); week 3's chain is the newest
	timeutil.MockSet(start.Add(8*week + time.Hour))
	require.NoError(t, repobundle.DeleteExpired(db.DefaultContext))
	for _, b := range fulls[:3] {
		unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{ID: b.ID})
		assert.False(t, exists(b.Path))
	}
	unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: fulls[3].ID})
}

// fakeImmutableOffCluster points the off-cluster bundle store at a fake blob service whose container has
// version-level immutability (Azurite has none). It answers deletes, and lists two earlier versions of every blob;
// requests returns the deletes it got, as "DELETE <blob>[ <version>]".
func fakeImmutableOffCluster(t *testing.T) (requests func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		blob := strings.TrimPrefix(r.URL.Path, "/devstoreaccount1/c/")
		switch {
		case r.Method == http.MethodGet && q.Get("restype") == "container" && q.Get("comp") == "list":
			w.Header().Set("Content-Type", "application/xml")
			prefix := q.Get("prefix")
			fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><EnumerationResults ContainerName="c"><Prefix>%[1]s</Prefix><Blobs>`+
				`<Blob><Name>%[1]s</Name><VersionId>v1</VersionId><Properties/></Blob>`+
				`<Blob><Name>%[1]s</Name><VersionId>v2</VersionId><Properties/></Blob>`+
				`<Blob><Name>%[1]s.other</Name><VersionId>v3</VersionId><Properties/></Blob>`+
				`</Blobs><NextMarker/></EnumerationResults>`, prefix)
		case q.Get("restype") == "container":
			w.Header().Set("x-ms-immutable-storage-with-versioning-enabled", "true")
		case r.Method == http.MethodDelete:
			mu.Lock()
			got = append(got, strings.TrimSpace("DELETE "+blob+" "+q.Get("versionid")))
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	off, err := storage.NewBackupsOffCluster(t.Context(), &setting.Storage{
		Type: setting.AzureBlobStorageType,
		AzureBlobConfig: setting.AzureBlobStorageConfig{
			Endpoint: srv.URL + "/devstoreaccount1/", AccountName: "devstoreaccount1", AccountKey: azuriteKey, Container: "c",
		},
	}, false)
	require.NoError(t, err)
	require.True(t, off.Immutable())
	t.Cleanup(test.MockVariableValue(&repobundle.OffClusterStore, func() *storage.AzureBlobStorage { return off }))
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}
