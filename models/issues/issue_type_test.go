// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issues_test

import (
	"strings"
	"testing"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// org3 owns repo3 (issue 6, pull 12) and repo21 (issues 16, 17); org17 owns nothing with issues used here
const typesOrgID, otherOrgID = 3, 17

func newIssueType(t *testing.T, orgID int64, name string) *issues_model.IssueType {
	t.Helper()
	it := &issues_model.IssueType{OrgID: orgID, Name: name}
	require.NoError(t, issues_model.SaveIssueType(db.DefaultContext, it))
	return it
}

func newIssueField(t *testing.T, orgID int64, name, typ string, options ...string) *issues_model.IssueField {
	t.Helper()
	f := &issues_model.IssueField{OrgID: orgID, Name: name, Type: typ}
	for _, o := range options {
		f.Options = append(f.Options, &issues_model.IssueFieldOption{Name: o})
	}
	require.NoError(t, issues_model.SaveIssueField(db.DefaultContext, f))
	f, err := issues_model.GetIssueField(db.DefaultContext, orgID, f.ID)
	require.NoError(t, err)
	return f
}

func setValue(t *testing.T, issueID int64, f *issues_model.IssueField, raw string) {
	t.Helper()
	v, err := f.NormalizeValue(raw)
	require.NoError(t, err)
	require.NoError(t, issues_model.SetIssueFieldValues(db.DefaultContext, issueID, []*issues_model.IssueFieldValue{v}, nil))
}

func TestIssueTypeValidation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext

	it := &issues_model.IssueType{OrgID: typesOrgID, Name: " Bug ", Icon: "octicon-bug", Color: "F00"}
	require.NoError(t, issues_model.SaveIssueType(ctx, it))
	assert.Equal(t, "Bug", it.Name)
	assert.Equal(t, "#ff0000", it.Color)

	for name, bad := range map[string]*issues_model.IssueType{
		"empty name":   {OrgID: typesOrgID, Name: "  "},
		"long name":    {OrgID: typesOrgID, Name: strings.Repeat("a", 51)},
		"control char": {OrgID: typesOrgID, Name: "a\nb"},
		"bad icon":     {OrgID: typesOrgID, Name: "x", Icon: "octicon-not-there"},
		"bad color":    {OrgID: typesOrgID, Name: "x", Color: "red"},
	} {
		require.ErrorIs(t, issues_model.SaveIssueType(ctx, bad), util.ErrInvalidArgument, name)
	}
	require.ErrorIs(t, issues_model.SaveIssueType(ctx, &issues_model.IssueType{OrgID: typesOrgID, Name: "BUG"}), util.ErrAlreadyExist)
	// another organization may use the name
	newIssueType(t, otherOrgID, "bug")

	// an update by another organization's ID finds nothing to update
	_, err := issues_model.GetIssueType(ctx, otherOrgID, it.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	require.ErrorIs(t, issues_model.DeleteIssueType(ctx, otherOrgID, it.ID), util.ErrNotExist)
	found, err := issues_model.GetIssueTypeByName(ctx, typesOrgID, "bug")
	require.NoError(t, err)
	assert.Equal(t, it.ID, found.ID)
}

func TestIssueTypeDeleteClearsIssues(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	it := newIssueType(t, typesOrgID, "Task")
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6})
	require.NoError(t, issues_model.SetIssueTypeID(ctx, issue, it.ID))

	ids, _, err := issues_model.IssueIDs(ctx, &issues_model.IssuesOptions{RepoIDs: []int64{3}, TypeID: it.ID})
	require.NoError(t, err)
	assert.Equal(t, []int64{6}, ids)
	stats, err := issues_model.GetIssueStats(ctx, &issues_model.IssuesOptions{RepoIDs: []int64{3}, TypeID: it.ID})
	require.NoError(t, err)
	assert.EqualValues(t, 1, stats.AllCount)

	require.NoError(t, issues_model.DeleteIssueType(ctx, typesOrgID, it.ID))
	assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6}).TypeID)
	ids, _, err = issues_model.IssueIDs(ctx, &issues_model.IssuesOptions{RepoIDs: []int64{3}, TypeID: it.ID})
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestIssueFieldNormalizeValue(t *testing.T) {
	sel := &issues_model.IssueField{Name: "Priority", Type: issues_model.IssueFieldTypeSingleSelect, Options: []*issues_model.IssueFieldOption{{ID: 7, Name: "High", LowerName: "high"}}}
	v, err := sel.NormalizeValue(" HIGH ")
	require.NoError(t, err)
	assert.EqualValues(t, 7, v.OptionID)
	assert.Equal(t, "High", v.Display())
	_, err = sel.NormalizeValue("7") // an option is named, never given by ID
	require.ErrorIs(t, err, util.ErrInvalidArgument)

	for _, c := range []struct {
		typ, raw, want string
	}{
		{issues_model.IssueFieldTypeText, " customer A ", "customer A"},
		{issues_model.IssueFieldTypeNumber, "1.50", "1.5"},
		{issues_model.IssueFieldTypeNumber, "-3e2", "-300"},
		{issues_model.IssueFieldTypeDate, "2026-02-28", "2026-02-28"},
	} {
		v, err := (&issues_model.IssueField{Type: c.typ}).NormalizeValue(c.raw)
		require.NoError(t, err, c.raw)
		assert.Equal(t, c.want, v.Value, c.raw)
	}
	for _, c := range []struct{ typ, raw string }{
		{issues_model.IssueFieldTypeText, strings.Repeat("é", 256)},
		{issues_model.IssueFieldTypeText, "a\x00b"},
		{issues_model.IssueFieldTypeText, "a\nb"},
		{issues_model.IssueFieldTypeNumber, "abc"},
		{issues_model.IssueFieldTypeNumber, "NaN"},
		{issues_model.IssueFieldTypeNumber, "Inf"},
		{issues_model.IssueFieldTypeNumber, "1e400"},
		{issues_model.IssueFieldTypeDate, "2026-02-30"},
		{issues_model.IssueFieldTypeDate, "28.02.2026"},
		{issues_model.IssueFieldTypeDate, "2026-02-28T10:00:00Z"},
		{"unknown", "x"},
	} {
		_, err := (&issues_model.IssueField{Type: c.typ}).NormalizeValue(c.raw)
		require.ErrorIs(t, err, util.ErrInvalidArgument, "%s %q", c.typ, c.raw)
	}
}

func TestIssueFieldOptions(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext

	require.ErrorIs(t, issues_model.SaveIssueField(ctx, &issues_model.IssueField{OrgID: typesOrgID, Name: "x", Type: "list"}), util.ErrInvalidArgument)
	require.ErrorIs(t, issues_model.SaveIssueField(ctx, &issues_model.IssueField{OrgID: typesOrgID, Name: "x", Type: issues_model.IssueFieldTypeText, Options: []*issues_model.IssueFieldOption{{Name: "a"}}}), util.ErrInvalidArgument)
	require.ErrorIs(t, issues_model.SaveIssueField(ctx, &issues_model.IssueField{OrgID: typesOrgID, Name: "x", Type: issues_model.IssueFieldTypeSingleSelect, Options: []*issues_model.IssueFieldOption{{Name: "a"}, {Name: "A"}}}), util.ErrInvalidArgument)

	f := newIssueField(t, typesOrgID, "Priority", issues_model.IssueFieldTypeSingleSelect, "Low", "High")
	low, high := f.Options[0], f.Options[1]
	setValue(t, 6, f, "low")
	setValue(t, 16, f, "high")

	// rename by ID, keep by name, drop the rest: the dropped option's values go
	f.Options = []*issues_model.IssueFieldOption{{ID: high.ID, Name: "Urgent"}, {Name: "Medium"}}
	require.NoError(t, issues_model.SaveIssueField(ctx, f))
	f, err := issues_model.GetIssueField(ctx, typesOrgID, f.ID)
	require.NoError(t, err)
	require.Len(t, f.Options, 2)
	assert.Equal(t, high.ID, f.Options[0].ID)
	assert.Equal(t, "Urgent", f.Options[0].Name)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldOption{ID: low.ID})
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 6})
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 16, OptionID: high.ID})

	// a name can move from one option to another in one save
	f.Options = []*issues_model.IssueFieldOption{{ID: f.Options[1].ID, Name: "Urgent"}, {ID: high.ID, Name: "Medium"}}
	require.NoError(t, issues_model.SaveIssueField(ctx, f))

	// options of another field are refused, and so is a type change
	other := newIssueField(t, typesOrgID, "Size", issues_model.IssueFieldTypeSingleSelect, "S")
	f.Options = []*issues_model.IssueFieldOption{{ID: other.Options[0].ID, Name: "S"}}
	require.ErrorIs(t, issues_model.SaveIssueField(ctx, f), util.ErrInvalidArgument)
	other.Type = issues_model.IssueFieldTypeText
	other.Options = nil
	require.ErrorIs(t, issues_model.SaveIssueField(ctx, other), util.ErrInvalidArgument)

	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 16})
	require.NoError(t, issue.LoadFieldValues(ctx))
	require.Len(t, issue.FieldValues, 1)
	assert.Equal(t, "Medium", issue.FieldValues[0].Display())

	require.NoError(t, issues_model.DeleteIssueField(ctx, typesOrgID, f.ID))
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{FieldID: f.ID})
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldOption{FieldID: f.ID})
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldOption{FieldID: other.ID})
}

func TestIssueFieldValuesSetAndClear(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	f := newIssueField(t, typesOrgID, "Customer", issues_model.IssueFieldTypeText)
	setValue(t, 6, f, "ACME")
	setValue(t, 6, f, "Initech") // replaces
	assert.Equal(t, "Initech", unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 6, FieldID: f.ID}).Value)
	unittest.AssertCount(t, &issues_model.IssueFieldValue{IssueID: 6}, 1)
	require.NoError(t, issues_model.SetIssueFieldValues(ctx, 6, nil, []int64{f.ID}))
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 6})
}

func TestDropForeignIssueTypesAndFields(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	it := newIssueType(t, typesOrgID, "Bug")
	f := newIssueField(t, typesOrgID, "Customer", issues_model.IssueFieldTypeText)
	for _, id := range []int64{16, 15} { // repo21 and repo5
		issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: id})
		require.NoError(t, issues_model.SetIssueTypeID(ctx, issue, it.ID))
		setValue(t, id, f, "ACME")
	}

	// the same owner keeps them
	require.NoError(t, issues_model.DropForeignIssueTypesAndFields(ctx, 32, typesOrgID))
	assert.Equal(t, it.ID, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 16}).TypeID)
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 16})

	// another owner drops them, in that repository only
	require.NoError(t, issues_model.DropForeignIssueTypesAndFields(ctx, 32, otherOrgID))
	assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 16}).TypeID)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 16})
	assert.Equal(t, it.ID, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 15}).TypeID)
	unittest.AssertExistsAndLoadBean(t, &issues_model.IssueFieldValue{IssueID: 15})

	require.NoError(t, issues_model.DeleteOrgIssueTypesAndFields(ctx, typesOrgID))
	unittest.AssertNotExistsBean(t, &issues_model.IssueType{OrgID: typesOrgID})
	unittest.AssertNotExistsBean(t, &issues_model.IssueField{OrgID: typesOrgID})
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 15})
}
