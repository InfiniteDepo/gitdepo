// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package packages

import (
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	packages_model "forgejo.org/models/packages"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/util"
	"forgejo.org/services/authz"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Packages honour token limits: a link is checked with the credential's reducer.
func TestLinkToRepositoryHonoursReducer(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	private := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 2, OwnerID: owner.ID})
	public := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1, OwnerID: owner.ID})
	require.True(t, private.IsPrivate)
	require.False(t, public.IsPrivate)
	require.NoError(t, db.Insert(db.DefaultContext, &repo_model.RepoUnit{RepoID: private.ID, Type: unit.TypePackages}))

	pkg := &packages_model.Package{OwnerID: owner.ID, Type: packages_model.TypeGeneric, Name: "reducer", LowerName: "reducer"}
	require.NoError(t, db.Insert(db.DefaultContext, pkg))
	linkedTo := func() int64 {
		return unittest.AssertExistsAndLoadBean(t, &packages_model.Package{ID: pkg.ID}).RepoID
	}

	publicOnly := &authz.PublicReposAuthorizationReducer{}
	require.ErrorIs(t, LinkToRepository(db.DefaultContext, pkg, private, owner, publicOnly), util.ErrPermissionDenied)
	assert.Zero(t, linkedTo())

	selected := &authz.SpecificReposAuthorizationReducer{ResourceRepos: []authz.RepoGetter{&auth_model.AccessTokenResourceRepo{RepoID: public.ID}}}
	require.ErrorIs(t, LinkToRepository(db.DefaultContext, pkg, private, owner, selected), util.ErrPermissionDenied)
	assert.Zero(t, linkedTo())

	// no reducer limits nothing
	require.NoError(t, LinkToRepository(db.DefaultContext, pkg, private, owner, nil))
	assert.Equal(t, private.ID, linkedTo())
}
