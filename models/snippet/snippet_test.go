// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package snippet_test

import (
	"slices"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	snippet_model "forgejo.org/models/snippet"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	_ "forgejo.org/modules/testimport"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

// TestVisibility checks CanRead for the owners and viewers of the fixtures, and that the list query shows exactly
// the snippets CanRead allows.
func TestVisibility(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()

	type key struct {
		owner int64
		vis   snippet_model.Visibility
	}
	snippets := map[key]*snippet_model.Snippet{}
	// user2 (public user), org3 (public org; members 2, 4, 28), org22 (limited), org23 (private; member 5), user31
	// (private; follows user33, shares org19 with user20)
	for _, owner := range []int64{2, 3, 22, 23, 31} {
		for _, vis := range []snippet_model.Visibility{snippet_model.VisibilityPrivate, snippet_model.VisibilityInternal, snippet_model.VisibilityPublic} {
			s := &snippet_model.Snippet{OwnerID: owner, Title: "t", Visibility: vis}
			require.NoError(t, snippet_model.Insert(ctx, s))
			snippets[key{owner, vis}] = s
		}
	}
	user := func(id int64) *user_model.User {
		if id == 0 {
			return nil
		}
		return unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: id})
	}
	canRead := func(owner int64, vis snippet_model.Visibility, viewer int64) bool {
		s := *snippets[key{owner, vis}]
		s.Owner = nil
		ok, err := snippet_model.CanRead(ctx, &s, user(viewer))
		require.NoError(t, err)
		return ok
	}

	priv, internal, public := snippet_model.VisibilityPrivate, snippet_model.VisibilityInternal, snippet_model.VisibilityPublic
	// viewers: anonymous, admin 1, owner 2, org3 member 4, non-member 5, restricted 29, 33, 20
	assert.Equal(t, []bool{false, true, true, false, false, false, false, false}, readers(canRead, 2, priv))
	assert.Equal(t, []bool{false, true, true, true, true, false, true, true}, readers(canRead, 2, internal))
	assert.Equal(t, []bool{true, true, true, true, true, true, true, true}, readers(canRead, 2, public))
	assert.Equal(t, []bool{false, true, true, true, false, false, false, false}, readers(canRead, 3, priv))
	assert.Equal(t, []bool{false, true, true, true, true, false, true, true}, readers(canRead, 3, internal))
	// a restricted user sees no organization it isn't a member of
	assert.Equal(t, []bool{true, true, true, true, true, false, true, true}, readers(canRead, 3, public))
	assert.Equal(t, []bool{false, true, true, true, true, false, true, true}, readers(canRead, 22, public))     // limited: signed-in users who are not restricted
	assert.Equal(t, []bool{false, true, false, false, true, false, false, false}, readers(canRead, 23, public)) // user5 is a member
	// a private user: seen by the users it follows and those it shares an organization with
	assert.Equal(t, []bool{false, true, false, false, false, false, false, false}, readers(canRead, 31, priv))
	assert.Equal(t, []bool{false, true, false, false, false, false, true, true}, readers(canRead, 31, internal))
	assert.Equal(t, []bool{false, true, false, false, false, false, true, true}, readers(canRead, 31, public))

	t.Run("public not allowed", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Snippets.AllowPublic, false)()
		assert.Equal(t, []bool{false, true, true, true, true, false, true, true}, readers(canRead, 2, public))
		checkList(t, snippets, canRead)
	})
	checkList(t, snippets, canRead)

	t.Run("token identities see what anonymous users see", func(t *testing.T) {
		s := snippets[key{2, internal}]
		ok, err := snippet_model.CanRead(ctx, s, user_model.NewActionsUser())
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("a member blocked by the two-factor requirement is a non-member", func(t *testing.T) {
		require.NoError(t, user_model.UpdateUserCols(ctx, &user_model.User{ID: 23, RequireTwoFactor: true}, "require_two_factor"))
		defer func() {
			require.NoError(t, user_model.UpdateUserCols(ctx, &user_model.User{ID: 23}, "require_two_factor"))
		}()
		assert.Equal(t, []bool{false, true, false, false, false, false, false, false}, readers(canRead, 23, public))
		assert.Equal(t, []bool{false, true, false, false, false, false, false, false}, readers(canRead, 23, priv))
		checkList(t, snippets, canRead)
	})
}

func TestArchivedOrgNotWritable(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	for _, doer := range []int64{1, 2} { // admin, owner
		ok, err := snippet_model.CanWrite(t.Context(), org, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: doer}))
		require.NoError(t, err)
		assert.True(t, ok)
		org.IsArchived = true
		ok, err = snippet_model.CanWrite(t.Context(), org, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: doer}))
		require.NoError(t, err)
		assert.False(t, ok)
		org.IsArchived = false
	}
}

var viewers = []int64{0, 1, 2, 4, 5, 29, 33, 20}

func readers(canRead func(int64, snippet_model.Visibility, int64) bool, owner int64, vis snippet_model.Visibility) []bool {
	var out []bool
	for _, viewer := range viewers {
		out = append(out, canRead(owner, vis, viewer))
	}
	return out
}

func checkList[K comparable](t *testing.T, snippets map[K]*snippet_model.Snippet, canRead func(int64, snippet_model.Visibility, int64) bool) {
	t.Helper()
	for _, viewer := range viewers {
		var doer *user_model.User
		if viewer != 0 {
			doer = unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: viewer})
		}
		list, _, err := snippet_model.Search(t.Context(), snippet_model.SearchOptions{Doer: doer})
		require.NoError(t, err)
		var got, want []int64
		for _, s := range list {
			got = append(got, s.ID)
		}
		for _, s := range snippets {
			if canRead(s.OwnerID, s.Visibility, viewer) {
				want = append(want, s.ID)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		assert.Equal(t, want, got, "viewer %d", viewer)
	}
}

func TestAudit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	var since int64
	_, err := db.GetEngine(ctx).Table("audit_event").Select("COALESCE(MAX(id), 0)").Get(&since)
	require.NoError(t, err)

	user := &snippet_model.Snippet{OwnerID: 2, Title: "mine"}
	org := &snippet_model.Snippet{OwnerID: 3, Title: "ours"}
	for _, s := range []*snippet_model.Snippet{user, org} {
		require.NoError(t, snippet_model.Insert(ctx, s))
		s.Title, s.Visibility = "renamed", snippet_model.VisibilityInternal
		require.NoError(t, snippet_model.Update(ctx, s))
		s.Title = "renamed again" // the visibility is the same: nothing recorded
		require.NoError(t, snippet_model.Update(ctx, s))
	}
	require.NoError(t, snippet_model.Delete(ctx, user))
	require.NoError(t, snippet_model.DeleteByOwner(ctx, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})))
	unittest.AssertNotExistsBean(t, &snippet_model.Snippet{OwnerID: 3})

	var entries []*audit_model.Entry
	require.NoError(t, db.GetEngine(ctx).Where("id > ? AND target_type = ?", since, "snippet").OrderBy("id").Find(&entries))
	var actions []string
	for _, e := range entries {
		actions = append(actions, e.Action)
	}
	assert.Equal(t, []string{
		"account.snippet.created", "account.snippet.visibility_changed",
		"org.snippet.created", "org.snippet.visibility_changed",
		"account.snippet.deleted", "org.snippet.deleted",
	}, actions)
	assert.JSONEq(t, `{"from":"private","to":"internal"}`, entries[1].Data)
	assert.Equal(t, int64(2), entries[0].SubjectUserID)
	assert.Equal(t, int64(3), entries[2].OwnerID)
}
