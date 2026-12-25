// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	webhook_model "forgejo.org/models/webhook"
	"forgejo.org/modules/json"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	repo_router "forgejo.org/routers/web/repo"
	org_service "forgejo.org/services/org"
	"forgejo.org/tests"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// org3 is owned by user2 (Owners team) and has the public repository repo21 with issues 16 (#1, by user2) and 17
// (#2) but no git repository, and the private repo5 with issue 15 (#1); user4 is a member who isn't an owner, user5
// is no member.

func createIssueTypesAPI(t *testing.T, token string) (*api.IssueType, *api.IssueField, *api.IssueField) {
	t.Helper()
	req := NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_types", &api.CreateIssueTypeOption{Name: "Bug", Icon: "octicon-bug", Color: "#ff0000"}).AddTokenAuth(token)
	bug := decodeAs[api.IssueType](t, MakeRequest(t, req, http.StatusCreated))
	req = NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_fields", &api.CreateIssueFieldOption{
		Name: "Priority", Type: "single_select",
		Options: []*api.IssueFieldSelectOption{{Name: "Low"}, {Name: "High"}},
	}).AddTokenAuth(token)
	priority := decodeAs[api.IssueField](t, MakeRequest(t, req, http.StatusCreated))
	req = NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_fields", &api.CreateIssueFieldOption{Name: "Estimate", Type: "number"}).AddTokenAuth(token)
	estimate := decodeAs[api.IssueField](t, MakeRequest(t, req, http.StatusCreated))
	return bug, priority, estimate
}

func TestAPIOrgIssueTypes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	ownerToken := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization)
	memberToken := getUserToken(t, "user4", auth_model.AccessTokenScopeWriteOrganization)

	// only owners change them
	req := NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_types", &api.CreateIssueTypeOption{Name: "Bug"}).AddTokenAuth(memberToken)
	MakeRequest(t, req, http.StatusForbidden)
	req = NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_fields", &api.CreateIssueFieldOption{Name: "Size", Type: "text"})
	MakeRequest(t, req, http.StatusUnauthorized)

	bug, priority, _ := createIssueTypesAPI(t, ownerToken)
	assert.Equal(t, "Bug", bug.Name)
	assert.Equal(t, "#ff0000", bug.Color)
	require.Len(t, priority.Options, 2)

	// validation
	for _, body := range []any{
		&api.CreateIssueTypeOption{Name: "x", Icon: "octicon-nope"},
		&api.CreateIssueTypeOption{Name: "x", Color: "blue"},
	} {
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_types", body).AddTokenAuth(ownerToken), http.StatusUnprocessableEntity)
	}
	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_types", &api.CreateIssueTypeOption{Name: "BUG"}).AddTokenAuth(ownerToken), http.StatusConflict)
	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_fields", &api.CreateIssueFieldOption{Name: "x", Type: "list"}).AddTokenAuth(ownerToken), http.StatusUnprocessableEntity)
	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_fields", &api.CreateIssueFieldOption{Name: "x", Type: "text", Options: []*api.IssueFieldSelectOption{{Name: "a"}}}).AddTokenAuth(ownerToken), http.StatusUnprocessableEntity)

	// anyone who can see the organization lists them
	req = NewRequest(t, "GET", "/api/v1/orgs/org3/issue_types")
	types := decodeAs[[]*api.IssueType](t, MakeRequest(t, req, http.StatusOK))
	require.Len(t, *types, 1)
	req = NewRequest(t, "GET", "/api/v1/orgs/org3/issue_fields")
	assert.Len(t, *decodeAs[[]*api.IssueField](t, MakeRequest(t, req, http.StatusOK)), 2)
	// a private organization's are hidden from strangers
	MakeRequest(t, NewRequest(t, "GET", "/api/v1/orgs/privated_org/issue_types"), http.StatusNotFound)

	// edit: rename the type, replace the options keeping High
	req = NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/orgs/org3/issue_types/%d", bug.ID), &api.EditIssueTypeOption{Name: new("Defect")}).AddTokenAuth(ownerToken)
	assert.Equal(t, "Defect", decodeAs[api.IssueType](t, MakeRequest(t, req, http.StatusOK)).Name)
	high := priority.Options[1]
	req = NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/orgs/org3/issue_fields/%d", priority.ID), &api.EditIssueFieldOption{
		Options: []*api.IssueFieldSelectOption{{ID: high.ID, Name: "High"}, {Name: "Medium"}},
	}).AddTokenAuth(ownerToken)
	edited := decodeAs[api.IssueField](t, MakeRequest(t, req, http.StatusOK))
	require.Len(t, edited.Options, 2)
	assert.Equal(t, high.ID, edited.Options[0].ID)
	assert.Equal(t, "Medium", edited.Options[1].Name)

	// another organization's ID is not found
	MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/orgs/org17/issue_types/%d", bug.ID)), http.StatusNotFound)

	MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/issue_types/%d", bug.ID)).AddTokenAuth(memberToken), http.StatusForbidden)
	MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/issue_types/%d", bug.ID)).AddTokenAuth(ownerToken), http.StatusNoContent)
	MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/issue_fields/%d", priority.ID)).AddTokenAuth(ownerToken), http.StatusNoContent)
	unittest.AssertNotExistsBean(t, &issues_model.IssueType{ID: bug.ID})
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldOption{FieldID: priority.ID})
}

func TestAPIIssueTypeAndFields(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	bug, priority, estimate := createIssueTypesAPI(t, getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	ownerToken := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteIssue)
	strangerToken := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteIssue)
	// a field of another organization, created directly
	foreign := &issues_model.IssueField{OrgID: 17, Name: "Customer", Type: issues_model.IssueFieldTypeText}
	require.NoError(t, issues_model.SaveIssueField(audit_model.WithSystem(t.Context(), "test"), foreign))

	issuesURL := "/api/v1/repos/org3/repo21/issues"
	req := NewRequestWithJSON(t, "POST", issuesURL, &api.CreateIssueOption{
		Title: "typed", Type: "bug", Fields: map[string]string{"Priority": "high", "estimate": "2.50"},
	}).AddTokenAuth(ownerToken)
	created := decodeAs[api.Issue](t, MakeRequest(t, req, http.StatusCreated))
	require.NotNil(t, created.Type)
	assert.Equal(t, bug.ID, created.Type.ID)
	require.Len(t, created.Fields, 2)
	assert.Equal(t, "Estimate", created.Fields[0].Name)
	assert.Equal(t, "2.5", created.Fields[0].Value)
	assert.Equal(t, "High", created.Fields[1].Value)
	assert.Equal(t, priority.Options[1].ID, created.Fields[1].OptionID)

	// refusals create nothing
	before := unittest.GetCount(t, &issues_model.Issue{RepoID: 32})
	for _, body := range []*api.CreateIssueOption{
		{Title: "x", Type: "Feature"},
		{Title: "x", Fields: map[string]string{"Customer": "ACME"}}, // org17's field
		{Title: "x", Fields: map[string]string{"Estimate": "two"}},
		{Title: "x", Fields: map[string]string{"Priority": "Urgent"}},
	} {
		MakeRequest(t, NewRequestWithJSON(t, "POST", issuesURL, body).AddTokenAuth(ownerToken), http.StatusUnprocessableEntity)
	}
	// someone who can't write issues may open one, but not set its type or fields
	MakeRequest(t, NewRequestWithJSON(t, "POST", issuesURL, &api.CreateIssueOption{Title: "x", Type: "Bug"}).AddTokenAuth(strangerToken), http.StatusForbidden)
	assert.Equal(t, before, unittest.GetCount(t, &issues_model.Issue{RepoID: 32}))

	// edit: clear the type and one field, the other keeps its value
	issueURL := fmt.Sprintf("%s/%d", issuesURL, created.Index)
	req = NewRequestWithJSON(t, "PATCH", issueURL, &api.EditIssueOption{Type: new(""), Fields: map[string]string{"Estimate": ""}}).AddTokenAuth(ownerToken)
	edited := decodeAs[api.Issue](t, MakeRequest(t, req, http.StatusCreated))
	assert.Nil(t, edited.Type)
	require.Len(t, edited.Fields, 1)
	assert.Equal(t, "Priority", edited.Fields[0].Name)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: created.ID, FieldID: estimate.ID})

	// a refused edit changes nothing else either
	req = NewRequestWithJSON(t, "PATCH", issueURL, &api.EditIssueOption{Title: "renamed", Fields: map[string]string{"Estimate": "x"}}).AddTokenAuth(ownerToken)
	MakeRequest(t, req, http.StatusUnprocessableEntity)
	assert.Equal(t, "typed", unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: created.ID}).Title)

	// the poster of an issue without write access can't set them
	req = NewRequestWithJSON(t, "POST", issuesURL, &api.CreateIssueOption{Title: "by user5"}).AddTokenAuth(strangerToken)
	own := decodeAs[api.Issue](t, MakeRequest(t, req, http.StatusCreated))
	req = NewRequestWithJSON(t, "PATCH", fmt.Sprintf("%s/%d", issuesURL, own.Index), &api.EditIssueOption{Type: new("Bug")}).AddTokenAuth(strangerToken)
	MakeRequest(t, req, http.StatusForbidden)

	// pull requests have none
	req = NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/issues/2", &api.EditIssueOption{Fields: map[string]string{"Estimate": "1"}}).AddTokenAuth(ownerToken)
	MakeRequest(t, req, http.StatusUnprocessableEntity)

	// deleting the option removes its values
	req = NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/orgs/org3/issue_fields/%d", priority.ID), &api.EditIssueFieldOption{
		Options: []*api.IssueFieldSelectOption{{ID: priority.Options[0].ID, Name: "Low"}},
	}).AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	MakeRequest(t, req, http.StatusOK)
	got := decodeAs[api.Issue](t, MakeRequest(t, NewRequest(t, "GET", issueURL), http.StatusOK))
	assert.Empty(t, got.Fields)
}

func TestIssueTypeWeb(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	bug, priority, _ := createIssueTypesAPI(t, getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	session := loginUser(t, "user2")
	// repo5 (issue 15 is #1) has a git repository; made public so user5 can read it
	_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET is_private = ? WHERE id = 5", false)
	require.NoError(t, err)
	// the fixtures have no issue index of repo5
	_, err = db.GetEngine(db.DefaultContext).Exec("INSERT INTO issue_index (group_id, max_index) VALUES (5, 1)")
	require.NoError(t, err)
	req := NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/repo5/issues", &api.CreateIssueOption{Title: "untyped"}).AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeWriteIssue))
	MakeRequest(t, req, http.StatusCreated)

	// the settings page lists them, and creates them
	resp := session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/issue_types"), http.StatusOK)
	assert.Contains(t, resp.Body.String(), "Priority")
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/issue_types/type", map[string]string{"name": "Task", "icon": "octicon-tasklist"}), http.StatusSeeOther)
	task := unittest.AssertExistsAndLoadBean(t, &issues_model.IssueType{OrgID: 3, LowerName: "task"})
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/issue_types/field", map[string]string{"name": "Due", "type": "date"}), http.StatusSeeOther)
	due := unittest.AssertExistsAndLoadBean(t, &issues_model.IssueField{OrgID: 3, LowerName: "due"})
	// a member who isn't an owner can't open the page
	loginUser(t, "user4").MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/issue_types"), http.StatusNotFound)

	// the sidebar form sets type and values
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/repo5/issues/1/type_fields", map[string]string{
		"type_id": strconv.FormatInt(bug.ID, 10),
		"field_" + strconv.FormatInt(priority.ID, 10): "Low",
		"field_" + strconv.FormatInt(due.ID, 10):      "2026-12-31",
	}), http.StatusSeeOther)
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 15})
	assert.Equal(t, bug.ID, issue.TypeID)
	assert.Equal(t, "2026-12-31", unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 15, FieldID: due.ID}).Value)
	resp = session.MakeRequest(t, NewRequest(t, "GET", "/org3/repo5/issues/1"), http.StatusOK)
	doc := NewHTMLParser(t, resp.Body)
	assert.Contains(t, doc.Find(".issue-type-value").Text(), "Bug")
	assert.Contains(t, doc.Find(".issue-field-value").Text(), "2026-12-31")
	doc.AssertElement(t, ".issue-type-fields-form", true)

	// an invalid value is refused with a message, and nothing changes
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/repo5/issues/1/type_fields", map[string]string{
		"type_id":                                strconv.FormatInt(task.ID, 10),
		"field_" + strconv.FormatInt(due.ID, 10): "tomorrow",
	}), http.StatusSeeOther)
	assert.Equal(t, bug.ID, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 15}).TypeID)

	// someone without write access sees the values but no form, and can't post it
	other := loginUser(t, "user5")
	doc = NewHTMLParser(t, other.MakeRequest(t, NewRequest(t, "GET", "/org3/repo5/issues/1"), http.StatusOK).Body)
	assert.Contains(t, doc.Find(".issue-type-value").Text(), "Bug")
	doc.AssertElement(t, ".issue-type-fields-form", false)
	other.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/repo5/issues/1/type_fields", map[string]string{"type_id": "0"}), http.StatusForbidden)

	// the list filter
	doc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/org3/repo5/issues?state=all&issue_type=%d", bug.ID)), http.StatusOK).Body)
	assert.Equal(t, 1, doc.Find("#issue-list .flex-item").Length())
	assert.Contains(t, doc.Find("#issue-list").Text(), unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 15}).Title)
	doc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/org3/repo5/issues?state=all&issue_type=%d", task.ID)), http.StatusOK).Body)
	assert.Equal(t, 0, doc.Find("#issue-list .flex-item").Length())
	doc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org3/repo5/issues?state=all"), http.StatusOK).Body)
	assert.Equal(t, 2, doc.Find("#issue-list .flex-item").Length())
	doc.AssertElement(t, ".list-header-issue-type", true)

	// another organization's type or field posted to the form is refused, and changes nothing
	foreignType := &issues_model.IssueType{OrgID: 17, Name: "Bug"}
	require.NoError(t, issues_model.SaveIssueType(audit_model.WithSystem(t.Context(), "test"), foreignType))
	foreignField := &issues_model.IssueField{OrgID: 17, Name: "Customer", Type: issues_model.IssueFieldTypeText}
	require.NoError(t, issues_model.SaveIssueField(audit_model.WithSystem(t.Context(), "test"), foreignField))
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/repo5/issues/1/type_fields", map[string]string{
		"type_id": strconv.FormatInt(foreignType.ID, 10),
	}), http.StatusSeeOther)
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/repo5/issues/1/type_fields", map[string]string{
		"field_" + strconv.FormatInt(foreignField.ID, 10): "ACME",
	}), http.StatusSeeOther)
	assert.Equal(t, bug.ID, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 15}).TypeID)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{FieldID: foreignField.ID})

	// the change is in the timeline
	doc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org3/repo5/issues/1"), http.StatusOK).Body)
	assert.Contains(t, doc.Find(".issue-type-fields-event").Text(), "Bug")

	// renaming an option in the settings form keeps its values
	low := priority.Options[0]
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/issue_types/field", map[string]string{
		"id": strconv.FormatInt(priority.ID, 10), "name": "Priority", "type": "single_select",
		"option_id": strconv.FormatInt(low.ID, 10), "option_name": "Minor",
	}), http.StatusSeeOther)
	renamed := unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldOption{ID: low.ID})
	assert.Equal(t, "Minor", renamed.Name)
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 15, OptionID: low.ID})
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldOption{ID: priority.Options[1].ID}) // left out: removed
	resp = session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/issue_types"), http.StatusOK)
	NewHTMLParser(t, resp.Body).AssertElement(t, fmt.Sprintf(`.issue-field-options input[name="option_id"][value="%d"]`, low.ID), true)

	// the owner deletes the type from the settings page: the issue has none afterwards
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/issue_types/type/delete", map[string]string{"id": strconv.FormatInt(bug.ID, 10)}), http.StatusSeeOther)
	assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 15}).TypeID)
}

func TestIssueTypesDroppedOnTransfer(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	bug, priority, _ := createIssueTypesAPI(t, getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteIssue, auth_model.AccessTokenScopeWriteRepository)
	req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/repo5/issues/1", &api.EditIssueOption{Type: new("Bug"), Fields: map[string]string{"Priority": "Low"}}).AddTokenAuth(token)
	MakeRequest(t, req, http.StatusCreated)
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 15, FieldID: priority.ID})

	// to user2's own namespace: org3's types and fields no longer apply
	req = NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/repo5/transfer", &api.TransferRepoOption{NewOwner: "user2"}).AddTokenAuth(token)
	MakeRequest(t, req, http.StatusAccepted)
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 15})
	assert.Zero(t, issue.TypeID)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 15})
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueType{ID: bug.ID})
	got := decodeAs[api.Issue](t, MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo5/issues/1").AddTokenAuth(token), http.StatusOK))
	assert.Nil(t, got.Type)
	assert.Empty(t, got.Fields)
}

func decodeAs[T any](t *testing.T, resp *httptest.ResponseRecorder) *T {
	t.Helper()
	v := new(T)
	DecodeJSON(t, resp, v)
	return v
}

func TestAPIIssueTypesTokenLimits(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	owner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization)
	bug, priority, _ := createIssueTypesAPI(t, owner)
	writeScope := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteOrganization}
	for name, token := range map[string]string{
		"public-only": getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopePublicOnly),
		"repo-only":   createFineGrainedRepoAccessToken(t, "user2", writeScope, []int64{32}),
	} {
		t.Run(name, func(t *testing.T) {
			for _, req := range []*RequestWrapper{
				NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_types", &api.CreateIssueTypeOption{Name: "Task"}),
				NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/orgs/org3/issue_types/%d", bug.ID), &api.EditIssueTypeOption{Name: new("Defect")}),
				NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/issue_types/%d", bug.ID)),
				NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_fields", &api.CreateIssueFieldOption{Name: "Size", Type: "text"}),
				NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/orgs/org3/issue_fields/%d", priority.ID), &api.EditIssueFieldOption{Name: new("Urgency")}),
				NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/issue_fields/%d", priority.ID)),
			} {
				MakeRequest(t, req.AddTokenAuth(token), http.StatusForbidden)
			}
		})
	}
	assert.Equal(t, "Bug", unittest.AssertExistsAndLoadBean(t, &issues_model.IssueType{ID: bug.ID}).Name)
	assert.Equal(t, "Priority", unittest.AssertExistsAndLoadBean(t, &issues_model.IssueField{ID: priority.ID}).Name)
	unittest.AssertNotExistsBean(t, &issues_model.IssueType{OrgID: 3, LowerName: "task"})
}

func TestIssueTypesArchivedOrg(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	bug, _, _ := createIssueTypesAPI(t, getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	archiveOrg3(t, false)
	token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization)
	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/issue_types", &api.CreateIssueTypeOption{Name: "Task"}).AddTokenAuth(token), http.StatusForbidden)
	MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/orgs/org3/issue_types/%d", bug.ID)).AddTokenAuth(token), http.StatusForbidden)
	session := loginUser(t, "user2")
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/issue_types/type", map[string]string{"name": "Task"}), http.StatusForbidden)
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/issue_types/type/delete", map[string]string{"id": strconv.FormatInt(bug.ID, 10)}), http.StatusForbidden)
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueType{ID: bug.ID})
	unittest.AssertNotExistsBean(t, &issues_model.IssueType{OrgID: 3, LowerName: "task"})
}

func TestIssueTypeKeywordFilter(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	bug, _, _ := createIssueTypesAPI(t, getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteIssue)
	create := func(title, typ string, closed bool) {
		req := NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/repo5/issues", &api.CreateIssueOption{Title: title, Type: typ, Closed: closed}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusCreated)
	}
	_, err := db.GetEngine(db.DefaultContext).Exec("INSERT INTO issue_index (group_id, max_index) VALUES (5, 1)")
	require.NoError(t, err)
	create("zebra open typed", "Bug", false)
	create("zebra closed typed", "Bug", true)
	create("zebra untyped", "", false)
	create("other typed", "Bug", false)
	require.NoError(t, queue.GetManager().FlushAll(t.Context(), 10*time.Second))

	session := loginUser(t, "user2")
	list := func(query string) (titles []string, counts string) {
		t.Helper()
		doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org3/repo5/issues?"+query), http.StatusOK).Body)
		doc.Find("#issue-list .flex-item-title a").Each(func(_ int, s *goquery.Selection) { titles = append(titles, strings.TrimSpace(s.Text())) })
		counts = strings.Join(strings.Fields(doc.Find(`[data-test-name="open-issue-count"]`).First().Text()+" "+doc.Find(`[data-test-name="closed-issue-count"]`).First().Text()), " ")
		return titles, counts
	}
	typeParam := fmt.Sprintf("&issue_type=%d", bug.ID)

	titles, counts := list("q=zebra" + typeParam)
	assert.Equal(t, []string{"zebra open typed"}, titles)
	assert.Equal(t, "1 Open 1 Closed", counts)
	titles, _ = list("q=zebra&state=closed" + typeParam)
	assert.Equal(t, []string{"zebra closed typed"}, titles)
	// the keyword's own syntax still applies
	titles, _ = list("q=zebra+is:closed" + typeParam)
	assert.Equal(t, []string{"zebra closed typed"}, titles)
	titles, counts = list("q=zebra")
	assert.Len(t, titles, 2)
	assert.Equal(t, "2 Open 1 Closed", counts)
	titles, counts = list("state=open" + typeParam)
	assert.ElementsMatch(t, []string{"zebra open typed", "other typed"}, titles)
	assert.Equal(t, "2 Open 1 Closed", counts)

	// the other links of the list keep the type
	doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org3/repo5/issues?q=zebra"+typeParam), http.StatusOK).Body)
	href, _ := doc.Find(`[data-test-name="closed-issue-count"]`).Attr("href")
	assert.Contains(t, href, typeParam)
	assert.Positive(t, doc.Find(fmt.Sprintf(`.list-header-sort a[href*="issue_type=%d"]`, bug.ID)).Length())
	doc.AssertElement(t, fmt.Sprintf(`.issue-list-search input[name="issue_type"][value="%d"]`, bug.ID), true)
	doc.AssertElement(t, ".issue-type-search-cut", false)

	// past the cap, only the first hits are filtered by type, and the page says so; the counters and the pages cover
	// the same capped set, so every page up to the count has another issue
	for i := range 4 {
		create(fmt.Sprintf("zebra more %d", i), "Bug", false)
	}
	require.NoError(t, queue.GetManager().FlushAll(t.Context(), 10*time.Second))
	defer test.MockVariableValue(&repo_router.MaxIssueTypeSearchHits, 4)()
	defer test.MockVariableValue(&setting.UI.IssuePagingNum, 1)()
	doc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org3/repo5/issues?state=all&q=zebra"+typeParam), http.StatusOK).Body)
	doc.AssertElement(t, ".issue-type-search-cut", true)
	for _, state := range []string{"open", "closed", "all"} {
		_, counts = list("q=zebra&state=" + state + typeParam)
		var open, closed int
		_, err := fmt.Sscanf(counts, "%d Open %d Closed", &open, &closed)
		require.NoError(t, err)
		assert.LessOrEqual(t, open+closed, 4) // at most the capped hits
		assert.Positive(t, open)
		want := map[string]int{"open": open, "closed": closed, "all": open + closed}[state]
		seen := map[string]bool{}
		for page := 1; page <= want; page++ {
			titles, _ := list(fmt.Sprintf("q=zebra&state=%s&page=%d%s", state, page, typeParam))
			require.Len(t, titles, 1, "%s page %d", state, page)
			assert.False(t, seen[titles[0]], "%s page %d repeats %s", state, page, titles[0])
			seen[titles[0]] = true
		}
	}
}

func TestIssueTypeWebhookAndTimeline(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	ctx := audit_model.WithSystem(t.Context(), "test")
	hook := &webhook_model.Webhook{RepoID: 32, URL: "http://127.0.0.1:1/hook", HTTPMethod: "POST", ContentType: webhook_model.ContentTypeJSON, Type: "forgejo", Events: `{"send_everything":true}`, IsActive: true}
	require.NoError(t, webhook_model.CreateWebhook(ctx, hook, ""))
	payloads := func(action string) []*api.IssuePayload {
		t.Helper()
		tasks := []*webhook_model.HookTask{}
		require.NoError(t, db.GetEngine(ctx).Where("hook_id = ? AND event_type = ?", hook.ID, "issues").Asc("id").Find(&tasks))
		var out []*api.IssuePayload
		for _, task := range tasks {
			p := new(api.IssuePayload)
			require.NoError(t, json.Unmarshal([]byte(task.PayloadContent), p))
			if string(p.Action) == action {
				out = append(out, p)
			}
		}
		return out
	}

	createIssueTypesAPI(t, getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteIssue)
	req := NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/repo21/issues", &api.CreateIssueOption{Title: "hooked", Type: "Bug", Fields: map[string]string{"Priority": "High"}}).AddTokenAuth(token)
	created := decodeAs[api.Issue](t, MakeRequest(t, req, http.StatusCreated))

	// "opened" carries the type and fields
	opened := payloads("opened")
	require.Len(t, opened, 1)
	require.NotNil(t, opened[0].Issue.Type)
	assert.Equal(t, "Bug", opened[0].Issue.Type.Name)
	require.Len(t, opened[0].Issue.Fields, 1)
	assert.Equal(t, "High", opened[0].Issue.Fields[0].Value)

	// a change is an "edited" event with the new values; the same values send nothing
	issueURL := fmt.Sprintf("/api/v1/repos/org3/repo21/issues/%d", created.Index)
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", issueURL, &api.EditIssueOption{Fields: map[string]string{"Priority": "Low"}}).AddTokenAuth(token), http.StatusCreated)
	edited := payloads("edited")
	require.Len(t, edited, 1)
	require.Len(t, edited[0].Issue.Fields, 1)
	assert.Equal(t, "Low", edited[0].Issue.Fields[0].Value)
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", issueURL, &api.EditIssueOption{Fields: map[string]string{"Priority": "low"}}).AddTokenAuth(token), http.StatusCreated)
	assert.Len(t, payloads("edited"), 1)

	// the timeline renders each kind of change
	_, err := db.GetEngine(ctx).Exec("UPDATE repository SET is_private = ? WHERE id = 5", false)
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec("INSERT INTO issue_index (group_id, max_index) VALUES (5, 1)")
	require.NoError(t, err)
	repo5 := "/api/v1/repos/org3/repo5/issues"
	created = decodeAs[api.Issue](t, MakeRequest(t, NewRequestWithJSON(t, "POST", repo5, &api.CreateIssueOption{Title: "timeline"}).AddTokenAuth(token), http.StatusCreated))
	issueURL = fmt.Sprintf("%s/%d", repo5, created.Index)
	for _, edit := range []*api.EditIssueOption{
		{Type: new("Bug")},
		{Type: new(""), Fields: map[string]string{"Priority": "High", "Estimate": "3"}},
	} {
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", issueURL, edit).AddTokenAuth(token), http.StatusCreated)
	}
	require.NoError(t, issues_model.SaveIssueType(ctx, &issues_model.IssueType{OrgID: 3, Name: "Task <i>"}))
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", issueURL, &api.EditIssueOption{Type: new("Bug")}).AddTokenAuth(token), http.StatusCreated)
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", issueURL, &api.EditIssueOption{Type: new("Task <i>")}).AddTokenAuth(token), http.StatusCreated)

	doc := NewHTMLParser(t, MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/org3/repo5/issues/%d", created.Index)), http.StatusOK).Body)
	var events []string
	doc.Find(".issue-type-fields-event > .text").Each(func(_ int, s *goquery.Selection) {
		events = append(events, strings.Join(strings.Fields(s.Text()), " "))
	})
	require.Len(t, events, 4)
	assert.Contains(t, events[0], "user2 set the type to Bug")
	assert.Contains(t, events[1], "user2 removed the type Bug")
	assert.Contains(t, events[1], "changed the fields Estimate, Priority")
	assert.Contains(t, events[3], "user2 changed the type from Bug to Task <i>")
	// type names are user text: escaped, never markup
	html, err := doc.Find(".issue-type-fields-event > .text").Last().Html()
	require.NoError(t, err)
	assert.Contains(t, html, "<b>Task &lt;i&gt;</b>")
}

func TestIssueTypeValuesDeleted(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	_, priority, _ := createIssueTypesAPI(t, getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization))
	token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteIssue, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization)

	t.Run("issue delete", func(t *testing.T) {
		req := NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/repo21/issues", &api.CreateIssueOption{Title: "x", Fields: map[string]string{"Priority": "Low"}}).AddTokenAuth(token)
		created := decodeAs[api.Issue](t, MakeRequest(t, req, http.StatusCreated))
		unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: created.ID})
		MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/repos/org3/repo21/issues/%d", created.Index)).AddTokenAuth(token), http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: created.ID})
	})

	t.Run("repository delete", func(t *testing.T) {
		req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/repo5/issues/1", &api.EditIssueOption{Fields: map[string]string{"Priority": "High"}}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusCreated)
		unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 15})
		MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/repos/org3/repo5").AddTokenAuth(token), http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 15})
		unittest.AssertExistsAndLoadBean(t, &issues_model.IssueField{ID: priority.ID})
	})

	t.Run("organization delete", func(t *testing.T) {
		ctx := audit_model.WithSystem(t.Context(), "test")
		owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		org := &organization.Organization{Name: "issue-types-gone"}
		require.NoError(t, organization.CreateOrganization(ctx, org, owner))
		it := &issues_model.IssueType{OrgID: org.ID, Name: "Bug"}
		require.NoError(t, issues_model.SaveIssueType(ctx, it))
		f := &issues_model.IssueField{OrgID: org.ID, Name: "Priority", Type: issues_model.IssueFieldTypeSingleSelect, Options: []*issues_model.IssueFieldOption{{Name: "Low"}}}
		require.NoError(t, issues_model.SaveIssueField(ctx, f))
		require.NoError(t, db.Insert(ctx, &issues_model.IssueFieldValue{IssueID: 1, FieldID: f.ID, OptionID: f.Options[0].ID}))

		require.NoError(t, org_service.DeleteOrganization(ctx, org, false))
		unittest.AssertNotExistsBean(t, &issues_model.IssueType{OrgID: org.ID})
		unittest.AssertNotExistsBean(t, &issues_model.IssueField{OrgID: org.ID})
		unittest.AssertNotExistsBean(t, &issues_model.IssueFieldOption{FieldID: f.ID})
		unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{FieldID: f.ID})
		unittest.AssertExistsAndLoadBean(t, &issues_model.IssueField{ID: priority.ID})
	})
}
