// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoMountProblems(t *testing.T) {
	dirs := []string{"/var/lib/gitea/git/repositories", "/var/lib/gitea/git/repositories/.shares"}
	for _, tc := range []struct {
		fixture string
		want    []string
	}{
		{"aks-azurefiles-ok", nil},
		{"kind-ganesha-ok", nil},
		{"local", nil},
		{"aks-azurefiles-defaults", []string{
			"/var/lib/gitea/git/repositories is on NFS (gitdepoexample.file.core.windows.net:/gitdepoexample/pvc-6a1f at /var/lib/gitea) without the options git needs: lookupcache=positive",
		}},
		{"nfs3-soft", []string{
			"/var/lib/gitea/git/repositories is on NFS (filer:/export/git at /var/lib/gitea) without the options git needs: hard, lookupcache=positive, vers=4.1 or later (mounted with 3)",
		}},
		{"share-mount", []string{
			"/var/lib/gitea/git/repositories/.shares/p-12 is on NFS (filer:/p 12 at /var/lib/gitea/git/repositories/.shares/p-12) without the options git needs: vers=4.1 or later (mounted with 4.0)",
		}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			f, err := os.Open(filepath.Join("testdata", "mountinfo", tc.fixture+".txt"))
			require.NoError(t, err)
			defer f.Close()
			mounts, err := parseMountInfo(f)
			require.NoError(t, err)
			assert.Equal(t, tc.want, repoMountProblems(mounts, dirs))
		})
	}
}

func TestParseMountInfo(t *testing.T) {
	mounts, err := parseMountInfo(strings.NewReader(
		"36 35 98:0 /mnt1 /mnt\\0402 rw,noatime master:1 shared:2 - nfs4 srv:/a rw,vers=4.2,hard,lookupcache=pos\n"))
	require.NoError(t, err)
	require.Len(t, mounts, 1)
	assert.Equal(t, "/mnt 2", mounts[0].mountPoint)
	assert.Equal(t, "nfs4", mounts[0].fsType)
	assert.Equal(t, "srv:/a", mounts[0].source)
	assert.Equal(t, map[string]string{"rw": "", "noatime": "", "vers": "4.2", "hard": "", "lookupcache": "pos"}, mounts[0].options)

	for _, bad := range []string{"36 35 98:0 / /", "36 35 98:0 / / rw shared:1 nfs4 srv:/a rw", "36 35 98:0 / / rw - nfs4"} {
		_, err := parseMountInfo(strings.NewReader(bad + "\n"))
		assert.Error(t, err, bad)
	}
}

func TestMountOf(t *testing.T) {
	mounts := []mountEntry{
		{mountPoint: "/", fsType: "overlay"},
		{mountPoint: "/data", fsType: "ext4"},
		{mountPoint: "/data", fsType: "nfs4"}, // mounted over the first
		{mountPoint: "/database", fsType: "xfs"},
	}
	assert.Equal(t, "nfs4", mountOf(mounts, "/data/git").fsType)
	assert.Equal(t, "nfs4", mountOf(mounts, "/data").fsType)
	assert.Equal(t, "xfs", mountOf(mounts, "/database/x").fsType)
	assert.Equal(t, "overlay", mountOf(mounts, "/dat").fsType)
}

func TestNFSMountProblems(t *testing.T) {
	nfs := func(opts ...string) *mountEntry {
		m := &mountEntry{fsType: "nfs4", options: map[string]string{}}
		for _, o := range opts {
			k, v, _ := strings.Cut(o, "=")
			m.options[k] = v
		}
		return m
	}
	assert.Empty(t, nfsMountProblems(nfs("vers=4.1", "hard", "lookupcache=pos")))
	assert.Empty(t, nfsMountProblems(nfs("vers=4.2", "hard", "lookupcache=none")))
	assert.Empty(t, nfsMountProblems(nfs("nfsvers=4.1", "hard", "lookupcache=positive")))
	assert.Empty(t, nfsMountProblems(nfs("vers=5", "hard", "lookupcache=pos")))
	assert.Equal(t, []string{"hard"}, nfsMountProblems(nfs("vers=4.1", "hard", "softerr", "lookupcache=pos")))
	assert.Equal(t, []string{"hard"}, nfsMountProblems(nfs("vers=4.1", "lookupcache=pos")))
	assert.Equal(t, []string{"lookupcache=positive"}, nfsMountProblems(nfs("vers=4.1", "hard", "lookupcache=all")))
	assert.Equal(t, []string{"vers=4.1 or later (mounted with 4)"}, nfsMountProblems(nfs("vers=4", "hard", "lookupcache=pos")))
	assert.Equal(t, []string{"vers=4.1 or later (mounted with an unknown version)"}, nfsMountProblems(nfs("hard", "lookupcache=pos")))
	assert.Nil(t, nfsMountProblems(&mountEntry{fsType: "ext4", options: map[string]string{"soft": ""}}))
}

func TestResolvedPath(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(real, "data"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(real, "data"), filepath.Join(real, "link")))
	assert.Equal(t, filepath.Join(real, "data", "not", "yet"), resolvedPath(filepath.Join(dir, "link", "not", "yet")))
}
