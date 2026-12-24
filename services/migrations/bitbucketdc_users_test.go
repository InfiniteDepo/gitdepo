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
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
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
	require.NoError(t, organization.InsertUserGroup(ctx, &organization.UserGroup{Name: "creators", GrantsCreateOrganization: true}))
	require.NoError(t, organization.InsertUserGroup(ctx, &organization.UserGroup{Name: "here"}))
	require.NoError(t, organization.InsertUserGroup(ctx, &organization.UserGroup{Name: "elsewhere"}))
	existing, err := organization.GetUserGroupByName(ctx, "existing")
	require.NoError(t, err)
	require.NoError(t, organization.InsertUserGroupMember(ctx, existing.ID, 2, 0))
	org := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3})
	for name, teamID := range map[string]int64{"here": 2, "elsewhere": 1} {
		group, err := organization.GetUserGroupByName(ctx, name)
		require.NoError(t, err)
		require.NoError(t, organization.InsertUserGroupTeam(ctx, group.ID, unittest.AssertExistsAndLoadBean(t, &organization.Team{ID: teamID}), 0))
	}
	// the import goes to org 3; "elsewhere" is linked to the Owners team of org 3 and a team of org 17
	other := unittest.AssertExistsAndLoadBean(t, &organization.Team{OrgID: 17}, "org_id = 17")
	elsewhere, err := organization.GetUserGroupByName(ctx, "elsewhere")
	require.NoError(t, err)
	require.NoError(t, organization.InsertUserGroupTeam(ctx, elsewhere.ID, other, 0))

	// a login released by a rename is held for its cooldown
	defer test.MockVariableValue(&setting.Service.UsernameCooldownPeriod, 3)()
	require.NoError(t, db.Insert(ctx, &user_model.Redirect{LowerName: "renamed", RedirectUserID: 2, CreatedUnix: timeutil.TimeStampNow()}))

	user2Key := unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: 1})
	user9Key := unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: 3})
	fresh, fresh2 := newSSHKeyText(t), newSSHKeyText(t)
	zed := &user_model.User{Name: "zed", Email: "zed@example.com"}
	require.NoError(t, user_model.AdminCreateUser(ctx, zed, &user_model.CreateUserOverwriteOptions{IsActive: optional.Some(true)}))
	_, err = db.GetEngine(ctx).Where("uid = ?", zed.ID).Cols("is_activated").Update(&user_model.EmailAddress{IsActivated: false})
	require.NoError(t, err)
	d := bitbucketDirectoryMock(t, []bitbucketAccount{
		{ID: 101, Name: "alice", Slug: "alice", EmailAddress: "user2@example.com", Active: true},
		{ID: 102, Name: "bob", Slug: "bob", EmailAddress: "bob@example.com", DisplayName: "Bob\x1b[2J B", Active: true},
		{ID: 103, Name: "carol", Slug: "carol", EmailAddress: "carol@example.com", Active: false},
		{ID: 104, Name: "svc", Slug: "svc", EmailAddress: "svc@example.com", Active: true, Type: "SERVICE"},
		{ID: 105, Name: "user5", Slug: "user5", EmailAddress: "other@example.com", Active: true},
		{ID: 106, Name: "bad name", Slug: "bad-name", EmailAddress: "bad@example.com", Active: true},
		{ID: 107, Name: "renamed", Slug: "renamed", EmailAddress: "renamed@example.com", Active: true},
		// two Bitbucket users claim the site admin's address: neither matches it
		{ID: 108, Name: "mallory", Slug: "mallory", EmailAddress: "user1@example.com", Active: true},
		{ID: 109, Name: "mallory2", Slug: "mallory2", EmailAddress: "USER1@example.com", Active: true},

		// an existing user an admin made without a password, address not confirmed, with the same name and address
		{ID: 120, Name: "zed", Slug: "zed", EmailAddress: "zed@example.com", Active: true},
	}, map[string][]string{
		"existing":  {"alice", "bob", "carol"},
		"newgroup":  {"bob"},
		"admins":    {"bob"},
		"creators":  {"bob"},
		"here":      {"bob"},
		"elsewhere": {"bob"},
	}, map[string][]bitbucketSSHKey{
		"alice": { // alice is user2, an existing user: none of these is added
			{ID: 1, Text: user2Key.Content, Label: "mine"},
			{ID: 2, Text: fresh, Label: "laptop"},
		},
		"zed":      {{ID: 10, Text: newSSHKeyText(t)}},
		"mallory":  {{ID: 3, Text: fresh}},
		"mallory2": {{ID: 4, Text: fresh}},
		"bob": {
			{ID: 5, Text: user9Key.Content}, // another user's
			{ID: 6, Text: fresh2},           // a new user's new key
			{ID: 7, Text: fresh2},           // twice
			{ID: 8, Text: "not a key"},
			{ID: 9, Text: fresh, Label: "laptop"},
		},
	})

	report := &BitbucketImportReport{}
	p, err := newBitbucketPeople(ctx, d, org, report, 0)
	require.NoError(t, err)
	require.NotNil(t, p)

	status := func(item *BitbucketImportItem) string { return item.Status + " " + item.Reason }
	for _, c := range [][2]string{
		{"alice", "reused matched by email"},
		{"bob", "planned " + bitbucketPlaceholderReason},
		{"carol", "skipped bb_inactive"},
		{"svc", "skipped unmapped: a service account"},
		{"user5", "skipped name_taken"},
		{"bad name", "skipped the name isn't a usable login"},
		{"renamed", "skipped the name was released by a rename and can't be claimed yet"},
		{"mallory", "skipped email_shared"},
		{"mallory2", "skipped email_shared"},
		{"nobody", "skipped no email address in Bitbucket"},
		{"zed", "skipped email_not_activated"}, // not created by an import: never reused as one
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

	// rules and default reviewers follow the same decisions
	planner := &bitbucketPlanner{ctx: ctx, people: p}
	for name, reason := range map[string]string{"svc": "unmapped: a service account", "mallory": "email_shared", "bob": "created by this run", "user5": "name_taken"} {
		u, err := planner.matchUser(bitbucketAccount{Name: name, Active: true})
		assert.Nil(t, u, name)
		assert.Equal(t, bitbucketUnmatched(reason), err, name)
	}
	u, err := planner.matchUser(bitbucketAccount{Name: "alice", Active: true})
	require.NoError(t, err)
	assert.EqualValues(t, 2, u.ID)
	// not planned yet: decided the same way, without adding it to the plan
	d2 := p.directory["svc"]
	delete(p.users, "svc")
	_, err = planner.matchUser(d2)
	assert.Equal(t, bitbucketUnmatched("unmapped: a service account"), err)
	assert.NotContains(t, p.users, "svc")
	p.users["svc"] = &BitbucketImportItem{Status: BitbucketSkipped, Reason: "unmapped: a service account"}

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
	g, err = p.group("creators")
	require.NoError(t, err)
	assert.Equal(t, "reused members not imported: the user group gives a site role", status(g))
	g, err = p.group("elsewhere")
	require.NoError(t, err)
	assert.Equal(t, "reused members not imported: the user group is used elsewhere", status(g))
	g, err = p.group("here")
	require.NoError(t, err)
	assert.Equal(t, "reused ", status(g), "linked to the target organization only")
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
		"here: bob":       "planned ",
	}, members)

	require.NoError(t, p.planKeys())
	keys := map[string]string{}
	for _, item := range p.items {
		if item.Kind == "ssh_key" {
			keys[item.Bitbucket] = status(item)
		}
	}
	assert.Equal(t, map[string]string{
		"alice key 1": "skipped existing user: keys not changed",
		"alice key 2": "skipped existing user: keys not changed",
		"bob key 5":   "skipped belongs to another user",
		"bob key 6":   "planned ",
		"bob key 7":   "skipped listed twice",
		"bob key 8":   "skipped not a valid public key",
		"bob key 9":   "planned ",
	}, keys, "mallory, mallory2 and zed are skipped, so their keys aren't read")
	assert.False(t, report.Blocked)

	// a key without an expiry where the policy requires one blocks the import
	defer test.MockVariableValue(&setting.SSHKeyExpiry.Required, true)()
	report = &BitbucketImportReport{}
	p, err = newBitbucketPeople(ctx, d, org, report, 0)
	require.NoError(t, err)
	_, err = p.account(bitbucketAccount{Name: "bob", Active: true})
	require.NoError(t, err)
	require.NoError(t, p.planKeys())
	assert.True(t, report.Blocked)

	// apply: the user, the group, the memberships and the keys, once
	defer test.MockVariableValue(&setting.SSHKeyExpiry.Required, false)()
	report = &BitbucketImportReport{}
	p, err = newBitbucketPeople(ctx, d, org, report, 0)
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
	assert.False(t, created.IsActive, "a disabled placeholder")
	assert.True(t, created.ProhibitLogin)
	assert.Equal(t, "bob@example.com", created.Email)
	email := unittest.AssertExistsAndLoadBean(t, &user_model.EmailAddress{UID: created.ID})
	assert.False(t, email.IsActivated, "Bitbucket's address is not verified")
	_, err = user_model.GetUserByEmail(ctx, "bob@example.com")
	assert.True(t, user_model.IsErrUserNotExist(err), "no lookup by activated address finds it")
	newgroup, err := organization.GetUserGroupByName(ctx, "newgroup")
	require.NoError(t, err)
	isMember, err := organization.IsUserGroupMember(ctx, newgroup.ID, created.ID)
	require.NoError(t, err)
	assert.True(t, isMember)
	unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{OwnerID: created.ID, Content: fresh2})
	unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{OwnerID: created.ID, Content: fresh})
	unittest.AssertCount(t, &asymkey_model.PublicKey{Content: fresh}, 1) // bob's only
	unittest.AssertExistsAndLoadBean(t, &user_model.BitbucketImportUser{Server: d.baseURL.String(), BitbucketID: 102, Slug: "bob", UserID: created.ID})

	// a second plan reuses all of it
	report = &BitbucketImportReport{}
	p, err = newBitbucketPeople(ctx, d, org, report, 0)
	require.NoError(t, err)
	_, err = p.group("newgroup")
	require.NoError(t, err)
	require.NoError(t, p.planKeys())
	for _, item := range p.items {
		assert.NotEqual(t, BitbucketPlanned, item.Status, item.Kind+" "+item.Bitbucket)
	}
	assert.Equal(t, "reused "+bitbucketCreatedEarlier, status(p.users["bob"]), "through its bitbucket_import_user row")
	_, err = p.account(bitbucketAccount{Name: "zed", Active: true})
	require.NoError(t, err)
	assert.Equal(t, "skipped email_not_activated", status(p.users["zed"]))
	assert.Empty(t, unittest.GetCount(t, &asymkey_model.PublicKey{OwnerID: zed.ID}), "zed gets no keys")

	// merged by an admin into an account of its own (bob's, active now): an existing user, whose keys a plan never adds
	_, err = db.GetEngine(ctx).Where("user_id = ?", created.ID).Cols("merged").Update(&user_model.BitbucketImportUser{Merged: true})
	require.NoError(t, err)
	require.NoError(t, user_model.UpdateUserCols(actx, &user_model.User{ID: created.ID, IsActive: true}, "is_active", "prohibit_login"))
	_, err = db.GetEngine(ctx).Where("owner_id = ?", created.ID).Delete(new(asymkey_model.PublicKey))
	require.NoError(t, err)
	p, err = newBitbucketPeople(ctx, d, org, &BitbucketImportReport{}, 0)
	require.NoError(t, err)
	_, err = p.group("newgroup")
	require.NoError(t, err)
	require.NoError(t, p.planKeys())
	assert.Equal(t, "reused a placeholder was merged into it", status(p.users["bob"]))
	bobKeys := 0
	for _, item := range p.items {
		if item.Kind == "ssh_key" && item.Target == "bob" {
			bobKeys++
			assert.Equal(t, "skipped existing user: keys not changed", status(item))
		}
	}
	assert.Positive(t, bobKeys)
	_, err = db.GetEngine(ctx).Where("user_id = ?", created.ID).Cols("merged").Update(&user_model.BitbucketImportUser{Merged: false})
	require.NoError(t, err)
	require.NoError(t, user_model.UpdateUserCols(actx, &user_model.User{ID: created.ID, ProhibitLogin: true}, "is_active", "prohibit_login"))

	// a row whose user is gone counts for nothing, and a row of another server is not this one's
	require.NoError(t, db.Insert(ctx, &user_model.BitbucketImportUser{Server: d.baseURL.String(), BitbucketID: 120, UserID: 999999}))
	require.NoError(t, db.Insert(ctx, &user_model.BitbucketImportUser{Server: "https://other.example.com", BitbucketID: 120, UserID: zed.ID}))
	p, err = newBitbucketPeople(ctx, d, org, &BitbucketImportReport{}, 0)
	require.NoError(t, err)
	item, err := p.account(bitbucketAccount{Name: "zed", Active: true})
	require.NoError(t, err)
	assert.Equal(t, "skipped email_not_activated", status(item))

	// without its row, bob isn't recognised either
	_, err = db.GetEngine(ctx).Where("user_id = ?", created.ID).Delete(new(user_model.BitbucketImportUser))
	require.NoError(t, err)
	item, err = p.account(bitbucketAccount{Name: "bob", Active: true})
	require.NoError(t, err)
	assert.Equal(t, "skipped inactive", status(item), "a disabled placeholder is never matched by name")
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
	p, err := newBitbucketPeople(t.Context(), newBitbucketDataCenterDownloader(t.Context(), u, "", "", "tok"), nil, report, 0)
	require.ErrorIs(t, err, errBitbucketDenied)
	assert.Nil(t, p)
	require.Len(t, report.Items, 1)
	assert.Equal(t, BitbucketSkipped, report.Items[0].Status)
	assert.Equal(t, "the token has no admin rights in Bitbucket", report.Items[0].Reason)
}

func TestLinkBitbucketForkVisibility(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	public := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	private := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 2})
	require.False(t, public.IsPrivate)
	require.True(t, private.IsPrivate)

	status, reason, err := linkBitbucketFork(ctx, public, private)
	require.NoError(t, err)
	assert.Equal(t, BitbucketSkipped+" "+bitbucketPublicForkOfPrivate, status+" "+reason)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}).IsFork)
}
