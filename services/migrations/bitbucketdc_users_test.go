// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestFindBitbucketUser(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	require.NoError(t, db.Insert(ctx, &user_model.EmailAddress{UID: 4, Email: "user4-alt@example.com", LowerEmail: "user4-alt@example.com"}))

	for _, c := range []struct {
		name, email string
		user        string // the matched login, or "" for none
		reason      string
	}{
		{"someone-else", "user2@example.com", "user2", "matched by email"}, // by email, whatever the name
		{"user2", "", "user2", "matched by name: no email in Bitbucket"},   // by name only without an email
		{"user5", "nobody@example.com", "", "name_taken"},                  // never taken over by name when the emails differ
		{"newbie", "nobody@example.com", "", "no_user"},                    // created
		{"newbie", "", "", "no_user"},                                      // no email: the caller refuses to create
		{"user9", "user9@example.com", "", "inactive"},                     // an inactive user
		{"user37", "user37@example.com", "", "inactive"},                   // login prohibited
		{"x", "org3@example.com", "", "name_taken"},                        // an organization's address
		{"org3", "", "", "name_taken"},                                     // an organization's name
		{"user4", "user4-alt@example.com", "", "email_not_activated"},      // an address not activated
	} {
		u, how, err := findBitbucketUser(ctx, bitbucketAccount{Name: c.name, EmailAddress: c.email, Active: true})
		if unmatched, ok := errors.AsType[bitbucketUnmatched](err); ok {
			how = string(unmatched)
		} else {
			require.NoError(t, err)
		}
		assert.Equal(t, c.reason, how, "%s %s", c.name, c.email)
		if c.user == "" {
			assert.Nil(t, u, "%s %s", c.name, c.email)
		} else if assert.NotNil(t, u, "%s %s", c.name, c.email) {
			assert.Equal(t, c.user, u.Name)
		}
	}
}

// bitbucketDirectoryMock serves Bitbucket's admin API: the users, the members of each group and each user's keys.
func bitbucketDirectoryMock(t *testing.T, users []bitbucketAccount, members map[string][]string, keys map[string][]bitbucketSSHKey) *BitbucketDataCenterDownloader {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))
	byName := map[string]bitbucketAccount{}
	for _, u := range users {
		byName[u.Name] = u
	}
	page := func(w http.ResponseWriter, values any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"isLastPage": true, "values": values})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/1.0/admin/users":
			page(w, users)
		case "/rest/api/1.0/admin/groups/more-members":
			values := []bitbucketAccount{}
			for _, name := range members[r.URL.Query().Get("context")] {
				values = append(values, byName[name])
			}
			page(w, values)
		case "/rest/ssh/1.0/keys":
			page(w, keys[r.URL.Query().Get("user")])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	return newBitbucketDataCenterDownloader(t.Context(), u, "", "", "tok")
}

func newSSHKeyText(t *testing.T) string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func TestBitbucketPeople(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	require.NoError(t, organization.InsertUserGroup(ctx, &organization.UserGroup{Name: "existing"}))
	require.NoError(t, organization.InsertUserGroup(ctx, &organization.UserGroup{Name: "admins", GrantsSiteAdmin: true}))
	existing, err := organization.GetUserGroupByName(ctx, "existing")
	require.NoError(t, err)
	require.NoError(t, organization.InsertUserGroupMember(ctx, existing.ID, 2, 0))

	user2Key := unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: 1})
	user9Key := unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: 3})
	fresh, fresh2 := newSSHKeyText(t), newSSHKeyText(t)
	d := bitbucketDirectoryMock(t, []bitbucketAccount{
		{Name: "alice", Slug: "alice", EmailAddress: "user2@example.com", Active: true},
		{Name: "bob", Slug: "bob", EmailAddress: "bob@example.com", DisplayName: "Bob\x1b[2J B", Active: true},
		{Name: "carol", Slug: "carol", EmailAddress: "carol@example.com", Active: false},
		{Name: "svc", Slug: "svc", EmailAddress: "svc@example.com", Active: true, Type: "SERVICE"},
		{Name: "user5", Slug: "user5", EmailAddress: "other@example.com", Active: true},
		{Name: "bad name", Slug: "bad-name", EmailAddress: "bad@example.com", Active: true},
		{Name: "dup", Slug: "dup", EmailAddress: "BOB@example.com", Active: true},
	}, map[string][]string{
		"existing": {"alice", "bob", "carol"},
		"newgroup": {"bob"},
		"admins":   {"bob"},
	}, map[string][]bitbucketSSHKey{
		"alice": {
			{ID: 1, Text: user2Key.Content, Label: "mine"}, // alice is user2, who has it: reused
			{ID: 2, Text: user9Key.Content},                // another user's
			{ID: 3, Text: fresh, Label: "laptop"},
			{ID: 4, Text: "not a key"},
		},
		"bob": {
			{ID: 5, Text: fresh},  // alice's above: another user's
			{ID: 6, Text: fresh2}, // a new user's new key
			{ID: 7, Text: fresh2}, // twice
		},
	})

	report := &BitbucketImportReport{}
	p, err := newBitbucketPeople(ctx, d, report, 0)
	require.NoError(t, err)
	require.NotNil(t, p)

	status := func(item *BitbucketImportItem) string { return item.Status + " " + item.Reason }
	for _, c := range [][2]string{
		{"alice", "reused matched by email"},
		{"bob", "planned created without a password: signs in through SSO or a password reset"},
		{"carol", "skipped bb_inactive"},
		{"svc", "skipped unmapped: a service account"},
		{"user5", "skipped name_taken"},
		{"bad name", "skipped the name isn't a usable login"},
		{"dup", "skipped another Bitbucket user has the same email address"},
		{"nobody", "skipped no email address in Bitbucket"},
	} {
		item, err := p.account(bitbucketAccount{Name: c[0], Active: true})
		require.NoError(t, err)
		assert.Equal(t, c[1], status(item), c[0])
	}
	bob := p.users["bob"]
	assert.Equal(t, "bob@example.com", bob.email)
	assert.Equal(t, "Bob?[2J B", bob.description, "control characters stripped")
	again, err := p.account(bitbucketAccount{Name: "BOB", Active: true})
	require.NoError(t, err)
	assert.Same(t, bob, again, "one item per user")

	// groups: the same name maps to the user group; members only for a group without a site role
	g, err := p.group("existing")
	require.NoError(t, err)
	assert.Equal(t, "reused ", status(g))
	g, err = p.group("newgroup")
	require.NoError(t, err)
	assert.Equal(t, "planned ", status(g))
	g, err = p.group("Existing")
	require.NoError(t, err)
	assert.Equal(t, "skipped a user group of another case exists", status(g))
	g, err = p.group("dev team")
	require.NoError(t, err)
	assert.Equal(t, "skipped the name isn't a usable user group name", status(g))
	g, err = p.group("admins")
	require.NoError(t, err)
	assert.Equal(t, "reused members not imported: the user group gives a site role", status(g))
	members := map[string]string{}
	for _, item := range p.items {
		if item.Kind == "group_member" {
			members[item.Bitbucket] = status(item)
		}
	}
	assert.Equal(t, map[string]string{
		"existing: alice": "reused ",  // user2 is a member already
		"existing: bob":   "planned ", // created first
		"existing: carol": "skipped bb_inactive",
		"newgroup: bob":   "planned ",
	}, members)

	require.NoError(t, p.planKeys())
	keys := map[string]string{}
	for _, item := range p.items {
		if item.Kind == "ssh_key" {
			keys[item.Bitbucket] = status(item)
		}
	}
	assert.Equal(t, map[string]string{
		"alice key 1": "reused ",
		"alice key 2": "skipped belongs to another user",
		"alice key 3": "planned ",
		"alice key 4": "skipped not a valid public key",
		"bob key 5":   "skipped belongs to another user",
		"bob key 6":   "planned ",
		"bob key 7":   "skipped listed twice",
	}, keys)
	assert.False(t, report.Blocked)

	// a key without an expiry where the policy requires one blocks the import
	defer test.MockVariableValue(&setting.SSHKeyExpiry.Required, true)()
	report = &BitbucketImportReport{}
	p, err = newBitbucketPeople(ctx, d, report, 0)
	require.NoError(t, err)
	_, err = p.account(bitbucketAccount{Name: "alice", Active: true})
	require.NoError(t, err)
	require.NoError(t, p.planKeys())
	assert.True(t, report.Blocked)

	// apply: the user, the group, the memberships and the keys, once
	defer test.MockVariableValue(&setting.SSHKeyExpiry.Required, false)()
	report = &BitbucketImportReport{}
	p, err = newBitbucketPeople(ctx, d, report, 0)
	require.NoError(t, err)
	_, err = p.group("newgroup")
	require.NoError(t, err)
	require.NoError(t, p.planKeys())
	var failed []string
	actx := audit_model.WithActor(ctx, &audit_model.Actor{Type: audit_model.ActorCLI, Credential: audit_model.Credential{Type: audit_model.CredentialCLI}})
	p.apply(actx, func(item *BitbucketImportItem, err error) { failed = append(failed, item.Bitbucket+": "+err.Error()) })
	assert.Empty(t, failed)
	created := unittest.AssertExistsAndLoadBean(t, &user_model.User{LowerName: "bob"})
	assert.False(t, created.IsPasswordSet(), "no password")
	assert.True(t, created.IsActive)
	assert.Equal(t, "bob@example.com", created.Email)
	newgroup, err := organization.GetUserGroupByName(ctx, "newgroup")
	require.NoError(t, err)
	isMember, err := organization.IsUserGroupMember(ctx, newgroup.ID, created.ID)
	require.NoError(t, err)
	assert.True(t, isMember)
	unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{OwnerID: created.ID, Content: fresh2})

	// a second plan reuses all of it
	report = &BitbucketImportReport{}
	p, err = newBitbucketPeople(ctx, d, report, 0)
	require.NoError(t, err)
	_, err = p.group("newgroup")
	require.NoError(t, err)
	require.NoError(t, p.planKeys())
	for _, item := range p.items {
		assert.NotEqual(t, BitbucketPlanned, item.Status, item.Kind+" "+item.Bitbucket)
	}
	assert.Equal(t, "reused matched by email", status(p.users["bob"]))
}

func TestBitbucketPeopleWithoutAdmin(t *testing.T) {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	report := &BitbucketImportReport{}
	p, err := newBitbucketPeople(t.Context(), newBitbucketDataCenterDownloader(t.Context(), u, "", "", "tok"), report, 0)
	require.ErrorIs(t, err, errBitbucketDenied)
	assert.Nil(t, p)
	require.Len(t, report.Items, 1)
	assert.Equal(t, BitbucketSkipped, report.Items[0].Status)
	assert.Equal(t, "the token has no admin rights in Bitbucket", report.Items[0].Reason)
}
