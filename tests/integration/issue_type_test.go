// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	api "forgejo.org/modules/structs"
	"forgejo.org/tests"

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
	require.NoError(t, issues_model.SaveIssueField(db.DefaultContext, foreign))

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
