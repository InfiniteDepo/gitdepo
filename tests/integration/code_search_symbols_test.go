// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/indexer/code/zoekt"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/authz"
	"forgejo.org/services/codesearch"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const symbolMarker = "SymbolMarker560"

// A definition lookup searches only the repositories the viewer may read the code of, through the same readable
// set and live permission check as code search: a definition in a private repository never reaches a user who
// can't read it, neither across repositories nor when the repository is named.
func TestCodeSearchDefinitionsPermissions(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	codesearch.ReadableCache.Purge()
	t.Cleanup(codesearch.ReadableCache.Purge)

	repo := func(id int64) *repo_model.Repository {
		return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: id})
	}
	user := func(id int64) *user_model.User {
		if id == 0 {
			return nil
		}
		return unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: id})
	}

	// bleve and Elasticsearch have no symbols
	_, err := codesearch.FindDefinitions(t.Context(), user(2), nil, 0, nil, symbolMarker, 10)
	require.ErrorIs(t, err, code_indexer.ErrSymbolsNotSupported)

	// one zoekt search pod holds the index
	idx := zoekt.NewIndexer(t.TempDir())
	_, err = idx.Init(t.Context())
	require.NoError(t, err)
	t.Cleanup(idx.Close)
	srv := httptest.NewServer(code_indexer.PodHandler(idx))
	t.Cleanup(srv.Close)
	defer test.MockVariableValue(&setting.Indexer.RepoType, "zoekt")()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{srv.URL})()

	// repo1: user2, public. repo2: user2, private. Both define symbolMarker; repo1 also only uses it.
	admin := user(1)
	for id, content := range map[int64]string{
		1: "package x\n\n// " + symbolMarker + " is used here\nvar _ = " + symbolMarker + "\n\ntype " + symbolMarker + " struct{}\n",
		2: "package y\n\nfunc " + symbolMarker + "() {}\n",
	} {
		r := repo(id)
		_, err := files_service.ChangeRepoFiles(git.DefaultContext, r, admin, &files_service.ChangeRepoFilesOptions{
			Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: "sym560.go", ContentReader: strings.NewReader(content)}},
			OldBranch: r.DefaultBranch,
			NewBranch: r.DefaultBranch,
		})
		require.NoError(t, err)
		code_indexer.UpdateRepoIndexer(r)
	}

	find := func(t *testing.T, doer *user_model.User, in *repo_model.Repository) []int64 {
		t.Helper()
		defs, err := codesearch.FindDefinitions(t.Context(), doer, nil, 0, in, symbolMarker, 10)
		require.NoError(t, err)
		var ids []int64
		for _, d := range defs {
			require.NotNil(t, d.Repo)
			assert.True(t, d.SearchBased)
			assert.Equal(t, "sym560.go", d.Filename)
			if d.Repo.ID == 1 {
				assert.Equal(t, 6, d.Line, "the definition, not the uses")
			}
			ids = append(ids, d.Repo.ID)
		}
		slices.Sort(ids)
		return ids
	}
	// the shards are picked up asynchronously
	require.Eventually(t, func() bool {
		defs, err := codesearch.FindDefinitions(db.DefaultContext, admin, nil, 0, nil, symbolMarker, 10)
		return err == nil && len(defs) == 2
	}, 10*time.Second, 100*time.Millisecond)

	for _, c := range []struct {
		name           string
		doer           int64
		all, inPrivate []int64
		inPublic       []int64
	}{
		{"anonymous", 0, []int64{1}, nil, []int64{1}},
		{"other user", 5, []int64{1}, nil, []int64{1}},
		{"restricted", 29, nil, nil, nil},
		{"owner", 2, []int64{1, 2}, []int64{2}, []int64{1}},
		{"site admin", 1, []int64{1, 2}, []int64{2}, []int64{1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.all, find(t, user(c.doer), nil))
			assert.Equal(t, c.inPrivate, find(t, user(c.doer), repo(2)))
			assert.Equal(t, c.inPublic, find(t, user(c.doer), repo(1)))
		})
	}

	// a public-only token sees no definition in a private repository, even its owner's or a site admin's
	t.Run("public-only token", func(t *testing.T) {
		for _, doer := range []int64{1, 2} {
			reducer := &authz.PublicReposAuthorizationReducer{}
			defs, err := codesearch.FindDefinitions(t.Context(), user(doer), reducer, 0, nil, symbolMarker, 10)
			require.NoError(t, err)
			require.Len(t, defs, 1, doer)
			assert.EqualValues(t, 1, defs[0].Repo.ID)
			defs, err = codesearch.FindDefinitions(t.Context(), user(doer), reducer, 0, repo(2), symbolMarker, 10)
			require.NoError(t, err)
			assert.Empty(t, defs, doer)
		}
	})

	// a permission lost while the readable set is cached hides the repository
	t.Run("revoked while cached", func(t *testing.T) {
		member := user(5)
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		require.NoError(t, repo_module.AddCollaborator(ctx, repo(2), member, perm.AccessModeRead))
		codesearch.ReadableCache.Purge()
		assert.Equal(t, []int64{1, 2}, find(t, member, nil))
		assert.Equal(t, []int64{2}, find(t, member, repo(2)))

		require.NoError(t, repo_module.DeleteCollaboration(ctx, repo(2), member.ID))
		assert.Equal(t, []int64{1}, find(t, member, nil))
		assert.Empty(t, find(t, member, repo(2)))
	})
}
