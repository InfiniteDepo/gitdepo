// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issues_test

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/util"

	"code.forgejo.org/xorm/xorm/contexts"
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

func change(t *testing.T, issueID int64, typeID *int64, values map[int64]string) (bool, error) {
	t.Helper()
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: issueID})
	doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	return issues_model.ChangeIssueTypeAndFields(db.DefaultContext, doer, issue, typesOrgID, typeID, values, false)
}

func setValue(t *testing.T, issueID int64, f *issues_model.IssueField, raw string) {
	t.Helper()
	_, err := change(t, issueID, nil, map[int64]string{f.ID: raw})
	require.NoError(t, err)
}

func setType(t *testing.T, issueID, typeID int64) {
	t.Helper()
	_, err := change(t, issueID, &typeID, nil)
	require.NoError(t, err)
}

func TestIssueTypeValidation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext

	it := &issues_model.IssueType{OrgID: typesOrgID, Name: " Bug ", Icon: "octicon-bug", Color: "F00"}
	require.NoError(t, issues_model.SaveIssueType(ctx, it))
	assert.Equal(t, "Bug", it.Name)
	assert.Equal(t, "#ff0000", it.Color)
	blank := &issues_model.IssueType{OrgID: typesOrgID, Name: "Blank", Color: "  "} // no colour
	require.NoError(t, issues_model.SaveIssueType(ctx, blank))
	assert.Empty(t, blank.Color)

	for name, bad := range map[string]*issues_model.IssueType{
		"empty name":   {OrgID: typesOrgID, Name: "  "},
		"long name":    {OrgID: typesOrgID, Name: strings.Repeat("a", 51)},
		"control char": {OrgID: typesOrgID, Name: "a\nb"},
		"bidi control": {OrgID: typesOrgID, Name: "a\u202eb"},
		"bidi isolate": {OrgID: typesOrgID, Name: "a\u2066b"},
		"zero width":   {OrgID: typesOrgID, Name: "a\u200bb"},
		"byte order":   {OrgID: typesOrgID, Name: "\ufeffab"},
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
	setType(t, 6, it.ID)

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
		{issues_model.IssueFieldTypeNumber, "+1.5", "1.5"},
		{issues_model.IssueFieldTypeNumber, "15e-1", "1.5"},
		{issues_model.IssueFieldTypeNumber, ".5", "0.5"},
		{issues_model.IssueFieldTypeNumber, "-0", "0"},
		{issues_model.IssueFieldTypeNumber, "0.1000000000000000055511151231257827", "0.1"},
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
		{issues_model.IssueFieldTypeNumber, "0x1p-2"},
		{issues_model.IssueFieldTypeNumber, "0x10"},
		{issues_model.IssueFieldTypeNumber, "1_000"},
		{issues_model.IssueFieldTypeNumber, "Infinity"},
		{issues_model.IssueFieldTypeNumber, "1e300"}, // its decimal form is longer than a value
		{issues_model.IssueFieldTypeText, "a\u202eb"},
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
	_, err := change(t, 6, nil, map[int64]string{f.ID: " "})
	require.NoError(t, err)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 6})
	_ = ctx
}

func TestDropForeignIssueTypesAndFields(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	it := newIssueType(t, typesOrgID, "Bug")
	f := newIssueField(t, typesOrgID, "Customer", issues_model.IssueFieldTypeText)
	for _, id := range []int64{16, 15} { // repo21 and repo5
		setType(t, id, it.ID)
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

func TestChangeIssueTypeAndFieldsTimeline(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	bug := newIssueType(t, typesOrgID, "Bug")
	task := newIssueType(t, typesOrgID, "Task")
	f := newIssueField(t, typesOrgID, "Priority", issues_model.IssueFieldTypeSingleSelect, "Low", "High")

	before := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6}).UpdatedUnix
	changed, err := change(t, 6, &bug.ID, map[int64]string{f.ID: "low"})
	require.NoError(t, err)
	assert.True(t, changed)
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6})
	assert.Equal(t, bug.ID, issue.TypeID)
	assert.Greater(t, issue.UpdatedUnix, before)
	c := unittest.AssertExistsAndLoadBean(t, &issues_model.Comment{IssueID: 6, Type: issues_model.CommentTypeIssueTypeFields})
	assert.Equal(t, issues_model.IssueTypeFieldsChange{TypeChanged: true, ToType: "Bug", Fields: []string{"Priority"}}, c.IssueTypeFieldsChange())

	// the same values change nothing and add no comment
	changed, err = change(t, 6, &bug.ID, map[int64]string{f.ID: "LOW"})
	require.NoError(t, err)
	assert.False(t, changed)
	unittest.AssertCount(t, &issues_model.Comment{IssueID: 6, Type: issues_model.CommentTypeIssueTypeFields}, 1)

	_, err = change(t, 6, &task.ID, nil)
	require.NoError(t, err)
	none := int64(0)
	_, err = change(t, 6, &none, map[int64]string{f.ID: ""})
	require.NoError(t, err)
	comments := []*issues_model.Comment{}
	require.NoError(t, db.GetEngine(ctx).Where("issue_id = 6 AND type = ?", issues_model.CommentTypeIssueTypeFields).Asc("id").Find(&comments))
	require.Len(t, comments, 3)
	assert.Equal(t, issues_model.IssueTypeFieldsChange{TypeChanged: true, FromType: "Bug", ToType: "Task"}, comments[1].IssueTypeFieldsChange())
	assert.Equal(t, issues_model.IssueTypeFieldsChange{TypeChanged: true, FromType: "Task", Fields: []string{"Priority"}}, comments[2].IssueTypeFieldsChange())

	// the stored type decides, not a stale copy of the issue
	stale := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6})
	stale.TypeID = bug.ID
	doer2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	changed, err = issues_model.ChangeIssueTypeAndFields(ctx, doer2, stale, typesOrgID, &none, nil, false)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Zero(t, stale.TypeID)

	// a real change: whether and from what come from the stored row (Task), not the copy (Bug)
	_, err = change(t, 6, &task.ID, nil)
	require.NoError(t, err)
	stale.TypeID = bug.ID
	changed, err = issues_model.ChangeIssueTypeAndFields(ctx, doer2, stale, typesOrgID, &bug.ID, nil, false)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, bug.ID, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6}).TypeID)
	last := new(issues_model.Comment)
	_, err = db.GetEngine(ctx).Where("issue_id = 6 AND type = ?", issues_model.CommentTypeIssueTypeFields).Desc("id").Get(last)
	require.NoError(t, err)
	assert.Equal(t, issues_model.IssueTypeFieldsChange{TypeChanged: true, FromType: "Task", ToType: "Bug"}, last.IssueTypeFieldsChange())

	// a new issue gets no comment
	doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	issue16 := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 16})
	changed, err = issues_model.ChangeIssueTypeAndFields(ctx, doer, issue16, typesOrgID, &bug.ID, nil, true)
	require.NoError(t, err)
	assert.True(t, changed)
	unittest.AssertNotExistsBean(t, &issues_model.Comment{IssueID: 16, Type: issues_model.CommentTypeIssueTypeFields})
}

func TestChangeIssueTypeAndFieldsRefusesMovedRepo(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	bug := newIssueType(t, typesOrgID, "Bug")
	f := newIssueField(t, typesOrgID, "Customer", issues_model.IssueFieldTypeText)
	issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6})

	// the repository row is locked first: a transfer locks it and then reads the type and field rows (in
	// DropForeignIssueTypesAndFields), so taking them first would deadlock against it on MySQL
	locks := recordLocks(t)
	_, err := change(t, 6, &bug.ID, map[int64]string{f.ID: "ACME"})
	require.NoError(t, err)
	assert.Equal(t, []string{"repository", "issue_type", "issue_field", "issue"}, locks())

	// the caller checked the old owner's type and field; the repository went to another owner before the change
	_, err = db.GetEngine(ctx).Exec("UPDATE issue SET type_id = 0 WHERE id = 6")
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec("DELETE FROM issue_field_value WHERE issue_id = 6")
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec("UPDATE repository SET owner_id = 2 WHERE id = ?", issue.RepoID)
	require.NoError(t, err)
	_, err = change(t, 6, &bug.ID, map[int64]string{f.ID: "ACME"})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	// every lock comes before the first read (on MySQL, a read fixes the snapshot of the reads that follow)
	assert.Equal(t, []string{"repository", "issue_type", "issue_field", "issue"}, locks()[4:])
	assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6}).TypeID)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 6})
}

func TestChangeIssueTypeAndFieldsRefusesGone(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	it := newIssueType(t, typesOrgID, "Bug")
	f := newIssueField(t, typesOrgID, "Priority", issues_model.IssueFieldTypeSingleSelect, "Low", "High")
	text := newIssueField(t, typesOrgID, "Customer", issues_model.IssueFieldTypeText)

	// checked by the caller, then deleted before the change: refused, nothing written
	require.NoError(t, issues_model.DeleteIssueType(ctx, typesOrgID, it.ID))
	_, err := change(t, 6, &it.ID, map[int64]string{text.ID: "ACME"})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 6})

	f.Options = f.Options[1:] // "Low" goes
	require.NoError(t, issues_model.SaveIssueField(ctx, f))
	_, err = change(t, 6, nil, map[int64]string{f.ID: "low", text.ID: "ACME"})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 6})

	require.NoError(t, issues_model.DeleteIssueField(ctx, typesOrgID, text.ID))
	_, err = change(t, 6, nil, map[int64]string{text.ID: "ACME"})
	require.ErrorIs(t, err, util.ErrInvalidArgument)

	// another organization's type and field
	other := newIssueType(t, otherOrgID, "Bug")
	otherField := newIssueField(t, otherOrgID, "Customer", issues_model.IssueFieldTypeText)
	_, err = change(t, 6, &other.ID, nil)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = change(t, 6, nil, map[int64]string{otherField.ID: "ACME"})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	unittest.AssertNotExistsBean(t, &issues_model.IssueFieldValue{IssueID: 6})
	assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6}).TypeID)
}

func TestChangeIssueTypeAndFieldsConcurrentFirstSet(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	f := newIssueField(t, typesOrgID, "Customer", issues_model.IssueFieldTypeText)
	doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 6})
			_, errs[i] = issues_model.ChangeIssueTypeAndFields(db.DefaultContext, doer, issue, typesOrgID, nil, map[int64]string{f.ID: fmt.Sprint("customer ", i)}, false)
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	unittest.AssertCount(t, &issues_model.IssueFieldValue{IssueID: 6, FieldID: f.ID}, 1)
}

func TestIssueListLoadTypesAndFields(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	it := newIssueType(t, typesOrgID, "Bug")
	f := newIssueField(t, typesOrgID, "Customer", issues_model.IssueFieldTypeText)
	g := newIssueField(t, typesOrgID, "Area", issues_model.IssueFieldTypeText)
	setType(t, 6, it.ID)
	setValue(t, 6, f, "ACME")
	setValue(t, 6, g, "UI")
	setValue(t, 16, f, "Initech")

	issues, err := issues_model.GetIssuesByIDs(ctx, []int64{6, 15, 16}, true)
	require.NoError(t, err)
	require.NoError(t, issues.LoadIssueTypes(ctx))
	require.NoError(t, issues.LoadFieldValues(ctx))
	byID := map[int64]*issues_model.Issue{}
	for _, issue := range issues {
		byID[issue.ID] = issue
	}
	assert.Equal(t, "Bug", byID[6].Type.Name)
	assert.Nil(t, byID[16].Type)
	require.Len(t, byID[6].FieldValues, 2)
	assert.Equal(t, "Area", byID[6].FieldValues[0].Field.Name) // by field name
	assert.Equal(t, "ACME", byID[6].FieldValues[1].Display())
	assert.Empty(t, byID[15].FieldValues)
	require.Len(t, byID[16].FieldValues, 1)

	ids, err := issues_model.FilterIssueIDsByType(ctx, []int64{16, 6, 15}, it.ID, optional.None[bool]())
	require.NoError(t, err)
	assert.Equal(t, []int64{6}, ids)
	ids, err = issues_model.FilterIssueIDsByType(ctx, []int64{16, 6, 15}, it.ID, optional.Some(false))
	require.NoError(t, err)
	assert.Equal(t, []int64{6}, ids)
	ids, err = issues_model.FilterIssueIDsByType(ctx, []int64{16, 6, 15}, it.ID, optional.Some(true))
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestIssueTypesAndFieldsAudit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	entry := func(action string, id int64) *audit_model.Entry {
		t.Helper()
		return unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: action, TargetID: id, OwnerID: typesOrgID})
	}

	it := newIssueType(t, typesOrgID, "Bug")
	entry("org.issue_type.created", it.ID)
	it.Name = "Defect"
	require.NoError(t, issues_model.SaveIssueType(ctx, it))
	assert.Contains(t, entry("org.issue_type.updated", it.ID).Data, `"before":{"name":"Bug"}`)
	require.NoError(t, issues_model.SaveIssueType(ctx, it)) // unchanged: nothing recorded
	unittest.AssertCount(t, &audit_model.Entry{Action: "org.issue_type.updated", TargetID: it.ID}, 1)
	setType(t, 6, it.ID)
	require.NoError(t, issues_model.DeleteIssueType(ctx, typesOrgID, it.ID))
	assert.Contains(t, entry("org.issue_type.deleted", it.ID).Data, `"counts":{"issues":1}`)

	f := newIssueField(t, typesOrgID, "Priority", issues_model.IssueFieldTypeSingleSelect, "Low", "High")
	assert.Contains(t, entry("org.issue_field.created", f.ID).Data, `"options":["Low","High"]`)
	setValue(t, 6, f, "low")
	f.Options = f.Options[1:]
	require.NoError(t, issues_model.SaveIssueField(ctx, f))
	assert.Contains(t, entry("org.issue_field.updated", f.ID).Data, `"counts":{"values":1}`)
	setValue(t, 6, f, "high")
	require.NoError(t, issues_model.DeleteIssueField(ctx, typesOrgID, f.ID))
	assert.Contains(t, entry("org.issue_field.deleted", f.ID).Data, `"counts":{"options":1,"values":1}`)
}

// lockHook records the tables of the no-op row-lock UPDATEs ("UPDATE t SET c = c").
type lockHook struct {
	mu     sync.Mutex
	tables []string
	off    bool
}

var noopUpdate = regexp.MustCompile(`^UPDATE (\w+) SET (\w+) = (\w+) WHERE`)

func (h *lockHook) BeforeProcess(c *contexts.ContextHook) (context.Context, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := noopUpdate.FindStringSubmatch(c.SQL); !h.off && m != nil && m[2] == m[3] {
		h.tables = append(h.tables, m[1])
	}
	return db.TracingHook{}.BeforeProcess(c)
}
func (*lockHook) AfterProcess(*contexts.ContextHook) error { return nil }

func recordLocks(t *testing.T) func() []string {
	engine, err := db.GetMasterEngine(db.GetEngine(db.DefaultContext))
	require.NoError(t, err)
	h := &lockHook{}
	engine.AddHook(h)
	t.Cleanup(func() { h.mu.Lock(); h.off = true; h.mu.Unlock() })
	return func() []string {
		h.mu.Lock()
		defer h.mu.Unlock()
		return slices.Clone(h.tables)
	}
}
