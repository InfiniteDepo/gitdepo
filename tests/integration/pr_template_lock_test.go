// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"testing"

	"forgejo.org/models/db"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/test"
	"forgejo.org/modules/translation"
	issue_service "forgejo.org/services/issue"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullRequestTemplateLock(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		orgOwner := forgery.CreateUser(t, nil)
		org := forgery.CreateOrganisation(t, orgOwner)
		member := forgery.CreateUser(t, nil)
		forgery.CreateTeam(t, org, &forgery.CreateTeamOptions{Mode: perm.AccessModeWrite, Members: []*user_model.User{member}})
		ownerSession := loginUser(t, orgOwner.Name)
		memberSession := loginUser(t, member.Name)

		forgery.CreateRepository(t, org.AsUser(), &forgery.CreateRepositoryOptions{
			Name: ".forgejo",
			Files: forgery.MapFS{
				".forgejo/PULL_REQUEST_TEMPLATE.md": forgery.MapFile("Org PR checklist"),
				".forgejo/ISSUE_TEMPLATE/bug.yaml":  forgery.MapFile(orgBugForm),
			},
		})
		own := forgery.CreateRepository(t, org.AsUser(), &forgery.CreateRepositoryOptions{
			Files: forgery.MapFS{
				".forgejo/PULL_REQUEST_TEMPLATE.md": forgery.MapFile("Repo PR checklist"),
				"docs/other.md":                     forgery.MapFile("Other repo file"),
				".forgejo/ISSUE_TEMPLATE/own.md":    mdTemplate("Own", "own body"),
			},
		})
		group, err := repo_model.CreateRepoGroup(db.DefaultContext, org.AsUser(), "tpl-lock", "")
		require.NoError(t, err)
		inProject := forgery.CreateRepository(t, org.AsUser(), &forgery.CreateRepositoryOptions{
			Files: forgery.MapFS{".forgejo/PULL_REQUEST_TEMPLATE.md": forgery.MapFile("Project repo PR checklist")},
		})
		require.NoError(t, repo_service.MoveRepository(db.DefaultContext, orgOwner, inProject, group.ID))
		inProject = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: inProject.ID})
		require.NoError(t, inProject.LoadOwner(db.DefaultContext))

		setLock := func(t *testing.T, session *TestSession, locked bool, status int) {
			t.Helper()
			values := map[string]string{}
			if locked {
				values["locked"] = "on"
			}
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/"+org.Name+"/settings/pull_request_template_lock", values), status)
		}
		isLocked := func(t *testing.T) bool {
			t.Helper()
			locked, err := issue_service.PullRequestTemplateLocked(db.DefaultContext, org.ID)
			require.NoError(t, err)
			return locked
		}

		t.Run("Off: the repository's own template wins", func(t *testing.T) {
			assert.Equal(t, "Repo PR checklist", comparePRTemplate(t, memberSession, own, ""))
			assert.Equal(t, "Project repo PR checklist", comparePRTemplate(t, memberSession, inProject, ""))
			assert.Equal(t, "Other repo file", comparePRTemplate(t, memberSession, own, "docs/other.md"))
		})

		t.Run("A member can't change it", func(t *testing.T) {
			setLock(t, memberSession, true, http.StatusNotFound)
			assert.False(t, isLocked(t))
		})

		t.Run("The owner locks it", func(t *testing.T) {
			resp := ownerSession.MakeRequest(t, NewRequest(t, "GET", "/org/"+org.Name+"/settings"), http.StatusOK)
			assert.Empty(t, test.BrandMentions(resp.Body.String()))
			NewHTMLParser(t, resp.Body).AssertElement(t, "#pull-request-template-lock input[name='locked']:not([checked])", true)

			since := auditMaxID(t)
			setLock(t, ownerSession, true, http.StatusSeeOther)
			assert.True(t, isLocked(t))
			data := auditData(t, auditOne(t, since, "org.pull_request_template_lock.changed"))
			assert.Equal(t, map[string]any{"locked": true}, data["after"])
			assert.Equal(t, map[string]any{"locked": false}, data["before"])

			resp = ownerSession.MakeRequest(t, NewRequest(t, "GET", "/org/"+org.Name+"/settings"), http.StatusOK)
			htmlDoc := NewHTMLParser(t, resp.Body)
			htmlDoc.AssertElement(t, "#pull-request-template-lock input[name='locked'][checked]", true)
			assert.Contains(t, htmlDoc.Find(".flash-success").Text(), translation.NewLocale("en-US").TrString("org.settings.pull_request_template_lock.saved"))
		})

		t.Run("On: every repository uses the organization's template", func(t *testing.T) {
			assert.Equal(t, "Org PR checklist", comparePRTemplate(t, memberSession, own, ""))
			assert.Equal(t, "Org PR checklist", comparePRTemplate(t, memberSession, inProject, ""))
			// ?template= can't pick a file of the repository instead
			assert.Equal(t, "Org PR checklist", comparePRTemplate(t, memberSession, own, "docs/other.md"))
			assert.Equal(t, "Org PR checklist", comparePRTemplate(t, memberSession, own, ".forgejo/PULL_REQUEST_TEMPLATE.md"))
		})

		t.Run("Issue templates are not locked", func(t *testing.T) {
			resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+own.FullName()+"/issue_templates"), http.StatusOK)
			var templates []map[string]any
			DecodeJSON(t, resp, &templates)
			require.Len(t, templates, 1)
			assert.Equal(t, "Own", templates[0]["name"])
		})

		t.Run("The owner unlocks it", func(t *testing.T) {
			since := auditMaxID(t)
			setLock(t, ownerSession, false, http.StatusSeeOther)
			assert.False(t, isLocked(t))
			data := auditData(t, auditOne(t, since, "org.pull_request_template_lock.changed"))
			assert.Equal(t, map[string]any{"locked": false}, data["after"])
			assert.Equal(t, "Repo PR checklist", comparePRTemplate(t, memberSession, own, ""))
		})
	})
}
