// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issues

import (
	"context"
	"errors"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/container"
	"forgejo.org/modules/json"
	"forgejo.org/modules/label"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// Issue types and custom fields are defined per organization and apply to the issues (not pull requests) of its
// repositories: an issue has at most one type (issue.type_id) and one value per field (issue_field_value).

const (
	MaxIssueTypesPerOrg     = 50
	MaxIssueFieldsPerOrg    = 50
	MaxIssueFieldOptions    = 100
	MaxIssueTypeNameLength  = 50
	MaxIssueFieldTextLength = 255
)

// IssueTypeIcons are the icons an issue type can have.
var IssueTypeIcons = []string{
	"octicon-issue-opened", "octicon-bug", "octicon-rocket", "octicon-tasklist", "octicon-checklist", "octicon-flame",
	"octicon-alert", "octicon-light-bulb", "octicon-shield", "octicon-question", "octicon-star", "octicon-tools",
	"octicon-goal", "octicon-zap", "octicon-beaker", "octicon-book",
}

// Field types
const (
	IssueFieldTypeSingleSelect = "single_select"
	IssueFieldTypeText         = "text"
	IssueFieldTypeNumber       = "number"
	IssueFieldTypeDate         = "date"
)

// IssueFieldTypes are the types a field can have.
var IssueFieldTypes = []string{IssueFieldTypeSingleSelect, IssueFieldTypeText, IssueFieldTypeNumber, IssueFieldTypeDate}

// IssueType is a type an issue of the organization's repositories can have (bug, feature, task, ...).
type IssueType struct {
	ID          int64              `xorm:"pk autoincr"`
	OrgID       int64              `xorm:"UNIQUE(s) NOT NULL"`
	Name        string             `xorm:"VARCHAR(50) NOT NULL"`
	LowerName   string             `xorm:"UNIQUE(s) VARCHAR(50) NOT NULL"`
	Icon        string             `xorm:"VARCHAR(50) NOT NULL DEFAULT ''"`
	Color       string             `xorm:"VARCHAR(7) NOT NULL DEFAULT ''"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

// IssueField is a custom field of the issues of the organization's repositories.
type IssueField struct {
	ID          int64               `xorm:"pk autoincr"`
	OrgID       int64               `xorm:"UNIQUE(s) NOT NULL"`
	Name        string              `xorm:"VARCHAR(50) NOT NULL"`
	LowerName   string              `xorm:"UNIQUE(s) VARCHAR(50) NOT NULL"`
	Type        string              `xorm:"VARCHAR(16) NOT NULL"`
	Options     []*IssueFieldOption `xorm:"-"`
	CreatedUnix timeutil.TimeStamp  `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp  `xorm:"updated"`
}

// IssueFieldOption is a choice of a single-select field.
type IssueFieldOption struct {
	ID        int64  `xorm:"pk autoincr"`
	FieldID   int64  `xorm:"UNIQUE(s) NOT NULL"`
	Name      string `xorm:"VARCHAR(50) NOT NULL"`
	LowerName string `xorm:"UNIQUE(s) VARCHAR(50) NOT NULL"`
	Sort      int    `xorm:"NOT NULL DEFAULT 0"`
}

// IssueFieldValue is the value of a field on an issue: OptionID for a single-select field, Value otherwise (a
// number as its decimal string in canonical form (NormalizeValue), a date as YYYY-MM-DD).
type IssueFieldValue struct {
	ID       int64  `xorm:"pk autoincr"`
	IssueID  int64  `xorm:"UNIQUE(s) NOT NULL"`
	FieldID  int64  `xorm:"UNIQUE(s) INDEX NOT NULL"`
	OptionID int64  `xorm:"INDEX NOT NULL DEFAULT 0"`
	Value    string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`

	Field  *IssueField       `xorm:"-"`
	Option *IssueFieldOption `xorm:"-"`
}

func init() {
	db.RegisterModel(new(IssueType))
	db.RegisterModel(new(IssueField))
	db.RegisterModel(new(IssueFieldOption))
	db.RegisterModel(new(IssueFieldValue))
}

// Display is the value as shown to people: the option's name for a single-select field.
func (v *IssueFieldValue) Display() string {
	if v.Option != nil {
		return v.Option.Name
	}
	return v.Value
}

// plainText is true for valid UTF-8 without control, bidirectional-control or zero-width characters.
func plainText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }) && util.StripFormatting(s) == s
}

func checkName(what, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxIssueTypeNameLength || !plainText(name) {
		return "", util.NewInvalidArgumentErrorf("%s name must be 1 to %d characters without control or formatting characters", what, MaxIssueTypeNameLength)
	}
	return name, nil
}

// normalize checks the type's name, icon and colour and puts them in their stored form.
func (t *IssueType) normalize() (err error) {
	if t.Name, err = checkName("issue type", t.Name); err != nil {
		return err
	}
	t.LowerName = strings.ToLower(t.Name)
	if t.Icon == "" {
		t.Icon = IssueTypeIcons[0]
	} else if !slices.Contains(IssueTypeIcons, t.Icon) {
		return util.NewInvalidArgumentErrorf("unknown issue type icon")
	}
	if t.Color = strings.TrimSpace(t.Color); t.Color != "" {
		if t.Color, err = label.NormalizeColor(t.Color); err != nil {
			return util.NewInvalidArgumentErrorf("invalid issue type color")
		}
	}
	return nil
}

func nameTaken(ctx context.Context, bean any, orgID, id int64, lowerName string) error {
	has, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": orgID, "lower_name": lowerName}.And(builder.Neq{"id": id})).Exist(bean)
	if err != nil {
		return err
	} else if has {
		return util.NewAlreadyExistErrorf("the name is already used")
	}
	return nil
}

func (t *IssueType) auditFields() map[string]any {
	return map[string]any{"name": t.Name, "icon": t.Icon, "color": t.Color}
}

func recordIssueType(ctx context.Context, action string, t *IssueType, data map[string]any) error {
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, OwnerID: t.OrgID, TargetType: "issue_type", TargetID: t.ID,
		TargetName: t.Name, Data: data,
	})
}

func (f *IssueField) auditFields() map[string]any {
	options := make([]string, 0, len(f.Options))
	for _, o := range f.Options {
		options = append(options, o.Name)
	}
	return map[string]any{"name": f.Name, "type": f.Type, "options": options}
}

func recordIssueField(ctx context.Context, action string, f *IssueField, data map[string]any) error {
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, OwnerID: f.OrgID, TargetType: "issue_field", TargetID: f.ID,
		TargetName: f.Name, Data: data,
	})
}

// lockRows takes the row locks of the organization's rows ids of table (issue_type or issue_field) with a no-op
// update, so that a change of one waits for a change of an issue's type or values that uses it, and the other way
// round. Writers lock types, then fields (by ascending ID), then the issue.
func lockRows(ctx context.Context, table string, orgID int64, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, 0, len(ids)+2)
	args = append(args, "UPDATE "+table+" SET org_id = org_id WHERE org_id = ? AND id IN ("+strings.Repeat(",?", len(ids))[1:]+")", orgID)
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := db.Exec(ctx, args...)
	return err
}

// GetIssueTypesByOrgID returns the organization's issue types by name.
func GetIssueTypesByOrgID(ctx context.Context, orgID int64) ([]*IssueType, error) {
	types := make([]*IssueType, 0, 8)
	return types, db.GetEngine(ctx).Where("org_id = ?", orgID).Asc("lower_name").Find(&types)
}

// GetIssueType returns the organization's issue type id.
func GetIssueType(ctx context.Context, orgID, id int64) (*IssueType, error) {
	t := new(IssueType)
	has, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": orgID, "id": id}).Get(t)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("issue type does not exist")
	}
	return t, nil
}

// GetIssueTypeByName returns the organization's issue type of this name, in any case.
func GetIssueTypeByName(ctx context.Context, orgID int64, name string) (*IssueType, error) {
	t := new(IssueType)
	has, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": orgID, "lower_name": strings.ToLower(strings.TrimSpace(name))}).Get(t)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("issue type does not exist")
	}
	return t, nil
}

// SaveIssueType creates (ID 0) or updates an issue type of t.OrgID.
func SaveIssueType(ctx context.Context, t *IssueType) error {
	if err := t.normalize(); err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := nameTaken(ctx, new(IssueType), t.OrgID, t.ID, t.LowerName); err != nil {
			return err
		}
		if t.ID != 0 {
			if err := lockRows(ctx, "issue_type", t.OrgID, []int64{t.ID}); err != nil {
				return err
			}
			stored, err := GetIssueType(ctx, t.OrgID, t.ID)
			if err != nil {
				return err
			}
			if _, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": t.OrgID, "id": t.ID}).Cols("name", "lower_name", "icon", "color").Update(t); err != nil {
				return err
			}
			if changes := audit_model.Changes(stored.auditFields(), t.auditFields()); changes != nil {
				return recordIssueType(ctx, "org.issue_type.updated", t, changes)
			}
			return nil
		}
		if n, err := db.GetEngine(ctx).Where("org_id = ?", t.OrgID).Count(new(IssueType)); err != nil {
			return err
		} else if n >= MaxIssueTypesPerOrg {
			return util.NewInvalidArgumentErrorf("an organization has at most %d issue types", MaxIssueTypesPerOrg)
		}
		if err := db.Insert(ctx, t); err != nil {
			return err
		}
		return recordIssueType(ctx, "org.issue_type.created", t, t.auditFields())
	})
}

// DeleteIssueType deletes the organization's issue type id; its issues have no type afterwards.
func DeleteIssueType(ctx context.Context, orgID, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockRows(ctx, "issue_type", orgID, []int64{id}); err != nil {
			return err
		}
		t, err := GetIssueType(ctx, orgID, id)
		if err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).ID(id).Delete(new(IssueType)); err != nil {
			return err
		}
		res, err := db.GetEngine(ctx).Exec("UPDATE issue SET type_id = 0 WHERE type_id = ?", id)
		if err != nil {
			return err
		}
		issues, err := res.RowsAffected()
		if err != nil {
			return err
		}
		return recordIssueType(ctx, "org.issue_type.deleted", t, map[string]any{"name": t.Name, "counts": map[string]int64{"issues": issues}})
	})
}

// GetIssueFieldsByOrgID returns the organization's fields by name, with their options.
func GetIssueFieldsByOrgID(ctx context.Context, orgID int64) ([]*IssueField, error) {
	return findIssueFields(ctx, builder.Eq{"org_id": orgID})
}

func findIssueFields(ctx context.Context, cond builder.Cond) ([]*IssueField, error) {
	fields := make([]*IssueField, 0, 8)
	if err := db.GetEngine(ctx).Where(cond).Asc("lower_name").Find(&fields); err != nil || len(fields) == 0 {
		return fields, err
	}
	byID := make(map[int64]*IssueField, len(fields))
	ids := make([]int64, 0, len(fields))
	for _, f := range fields {
		byID[f.ID] = f
		ids = append(ids, f.ID)
	}
	options := make([]*IssueFieldOption, 0, len(fields))
	if err := db.GetEngine(ctx).In("field_id", ids).Asc("field_id", "sort", "id").Find(&options); err != nil {
		return nil, err
	}
	for _, o := range options {
		byID[o.FieldID].Options = append(byID[o.FieldID].Options, o)
	}
	return fields, nil
}

// GetIssueField returns the organization's field id with its options.
func GetIssueField(ctx context.Context, orgID, id int64) (*IssueField, error) {
	f := new(IssueField)
	has, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": orgID, "id": id}).Get(f)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("issue field does not exist")
	}
	return f, db.GetEngine(ctx).Where("field_id = ?", f.ID).Asc("sort", "id").Find(&f.Options)
}

// SaveIssueField creates (ID 0) or renames a field of f.OrgID and, for a single-select field, makes its options
// those of f.Options in that order: an option with an ID must be one of the field's, one without keeps the ID of
// the field's option of that name if there is one, and options left out are deleted with their values. A field's
// type can't change.
func SaveIssueField(ctx context.Context, f *IssueField) (err error) {
	if f.Name, err = checkName("field", f.Name); err != nil {
		return err
	}
	f.LowerName = strings.ToLower(f.Name)
	if !slices.Contains(IssueFieldTypes, f.Type) {
		return util.NewInvalidArgumentErrorf("unknown field type")
	}
	if f.Type != IssueFieldTypeSingleSelect && len(f.Options) > 0 {
		return util.NewInvalidArgumentErrorf("only a single-select field has options")
	}
	if len(f.Options) > MaxIssueFieldOptions {
		return util.NewInvalidArgumentErrorf("a field has at most %d options", MaxIssueFieldOptions)
	}
	seen := make(map[string]bool, len(f.Options))
	for _, o := range f.Options {
		if o.Name, err = checkName("option", o.Name); err != nil {
			return err
		}
		o.LowerName = strings.ToLower(o.Name)
		if seen[o.LowerName] {
			return util.NewInvalidArgumentErrorf("option names must be unique")
		}
		seen[o.LowerName] = true
	}

	return db.WithTx(ctx, func(ctx context.Context) error {
		e := db.GetEngine(ctx)
		if err := nameTaken(ctx, new(IssueField), f.OrgID, f.ID, f.LowerName); err != nil {
			return err
		}
		if f.ID == 0 {
			if n, err := e.Where("org_id = ?", f.OrgID).Count(new(IssueField)); err != nil {
				return err
			} else if n >= MaxIssueFieldsPerOrg {
				return util.NewInvalidArgumentErrorf("an organization has at most %d fields", MaxIssueFieldsPerOrg)
			}
			if err := db.Insert(ctx, f); err != nil {
				return err
			}
			if _, err := saveFieldOptions(ctx, f, nil); err != nil {
				return err
			}
			return recordIssueField(ctx, "org.issue_field.created", f, f.auditFields())
		}
		if err := lockRows(ctx, "issue_field", f.OrgID, []int64{f.ID}); err != nil {
			return err
		}
		stored, err := GetIssueField(ctx, f.OrgID, f.ID)
		if err != nil {
			return err
		}
		if stored.Type != f.Type {
			return util.NewInvalidArgumentErrorf("a field's type can't change")
		}
		if _, err := e.ID(f.ID).Cols("name", "lower_name").Update(f); err != nil {
			return err
		}
		removed, err := saveFieldOptions(ctx, f, stored.Options)
		if err != nil {
			return err
		}
		changes := audit_model.Changes(stored.auditFields(), f.auditFields())
		if changes == nil {
			return nil
		}
		changes["counts"] = map[string]int64{"values": removed}
		return recordIssueField(ctx, "org.issue_field.updated", f, changes)
	})
}

// saveFieldOptions stores the options of f (see SaveIssueField) and returns the number of values it removed with the
// options left out.
func saveFieldOptions(ctx context.Context, f *IssueField, stored []*IssueFieldOption) (removed int64, err error) {
	e := db.GetEngine(ctx)
	byID := make(map[int64]*IssueFieldOption, len(stored))
	byName := make(map[string]*IssueFieldOption, len(stored))
	for _, o := range stored {
		byID[o.ID] = o
		byName[o.LowerName] = o
	}
	kept := make(map[int64]bool, len(f.Options))
	for _, o := range f.Options {
		if o.ID != 0 {
			if byID[o.ID] == nil {
				return 0, util.NewInvalidArgumentErrorf("option %d is not an option of this field", o.ID)
			}
		} else if s := byName[o.LowerName]; s != nil && !kept[s.ID] {
			o.ID = s.ID
		}
		if o.ID != 0 {
			if kept[o.ID] {
				return 0, util.NewInvalidArgumentErrorf("option %d is listed twice", o.ID)
			}
			kept[o.ID] = true
		}
	}
	// deletes and renames first, so a name can move from one option to another
	for _, s := range stored {
		if !kept[s.ID] {
			if _, err := e.ID(s.ID).Delete(new(IssueFieldOption)); err != nil {
				return 0, err
			}
			n, err := e.Where("option_id = ?", s.ID).Delete(new(IssueFieldValue))
			if err != nil {
				return 0, err
			}
			removed += n
		} else if _, err := e.ID(s.ID).Cols("lower_name").Update(&IssueFieldOption{LowerName: "\x01" + strconv.FormatInt(s.ID, 10)}); err != nil {
			// a temporary name no option has (no control characters), so the renames below can't collide
			return 0, err
		}
	}
	for i, o := range f.Options {
		o.FieldID = f.ID
		o.Sort = i
		if o.ID != 0 {
			if _, err := e.ID(o.ID).Cols("name", "lower_name", "sort").Update(o); err != nil {
				return 0, err
			}
		} else if err := db.Insert(ctx, o); err != nil {
			return 0, err
		}
	}
	return removed, nil
}

// DeleteIssueField deletes the organization's field id with its options and values.
func DeleteIssueField(ctx context.Context, orgID, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockRows(ctx, "issue_field", orgID, []int64{id}); err != nil {
			return err
		}
		f, err := GetIssueField(ctx, orgID, id)
		if err != nil {
			return err
		}
		e := db.GetEngine(ctx)
		if _, err := e.ID(id).Delete(new(IssueField)); err != nil {
			return err
		}
		options, err := e.Where("field_id = ?", id).Delete(new(IssueFieldOption))
		if err != nil {
			return err
		}
		values, err := e.Where("field_id = ?", id).Delete(new(IssueFieldValue))
		if err != nil {
			return err
		}
		return recordIssueField(ctx, "org.issue_field.deleted", f, map[string]any{
			"name": f.Name, "type": f.Type, "counts": map[string]int64{"options": options, "values": values},
		})
	})
}

// DeleteOrgIssueTypesAndFields deletes the organization's types and fields with their options and values. Its
// repositories, and so their issues, are gone already.
func DeleteOrgIssueTypesAndFields(ctx context.Context, orgID int64) error {
	fields := builder.Select("id").From("issue_field").Where(builder.Eq{"org_id": orgID})
	for _, bean := range []any{new(IssueFieldValue), new(IssueFieldOption)} {
		if _, err := db.GetEngine(ctx).In("field_id", fields).Delete(bean); err != nil {
			return err
		}
	}
	return db.DeleteBeans(ctx, &IssueField{OrgID: orgID}, &IssueType{OrgID: orgID})
}

// DropForeignIssueTypesAndFields clears the types and values of the repository's issues that are not of ownerID,
// the repository's new owner.
// It runs after the transfer wrote the repository row, and ChangeIssueTypeAndFields locks that row before the type,
// field and issue rows this reads and writes, so the two never wait for each other in a cycle.
func DropForeignIssueTypesAndFields(ctx context.Context, repoID, ownerID int64) error {
	if _, err := db.GetEngine(ctx).Exec(`UPDATE issue SET type_id = 0 WHERE repo_id = ? AND type_id <> 0 AND NOT EXISTS (
		SELECT 1 FROM issue_type WHERE issue_type.id = issue.type_id AND issue_type.org_id = ?)`, repoID, ownerID); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Exec(`DELETE FROM issue_field_value WHERE issue_id IN (SELECT id FROM issue WHERE repo_id = ?) AND NOT EXISTS (
		SELECT 1 FROM issue_field WHERE issue_field.id = issue_field_value.field_id AND issue_field.org_id = ?)`, repoID, ownerID)
	return err
}

// decimalNumber is the form of a number value: decimal digits with an optional sign, fraction and exponent (no hex,
// underscores, Inf or NaN, which strconv.ParseFloat also takes).
var decimalNumber = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

// NormalizeValue checks raw as a value of the field and returns it in its stored form. A field must have its
// options loaded. A number is stored as text in one canonical form, the shortest decimal (no exponent) that reads
// back as the same float64, so 1.50, +1.5 and 15e-1 are all "1.5" and -0 is "0"; digits past float64's precision
// are not kept.
func (f *IssueField) NormalizeValue(raw string) (*IssueFieldValue, error) {
	raw = strings.TrimSpace(raw)
	v := &IssueFieldValue{FieldID: f.ID, Field: f}
	switch f.Type {
	case IssueFieldTypeSingleSelect:
		for _, o := range f.Options {
			if o.LowerName == strings.ToLower(raw) {
				v.OptionID, v.Option = o.ID, o
				return v, nil
			}
		}
		return nil, util.NewInvalidArgumentErrorf("%q is not an option of field %q", raw, f.Name)
	case IssueFieldTypeText:
		if utf8.RuneCountInString(raw) > MaxIssueFieldTextLength || !plainText(raw) {
			return nil, util.NewInvalidArgumentErrorf("field %q takes at most %d characters without control or formatting characters", f.Name, MaxIssueFieldTextLength)
		}
		v.Value = raw
	case IssueFieldTypeNumber:
		if !decimalNumber.MatchString(raw) {
			return nil, util.NewInvalidArgumentErrorf("field %q takes a decimal number", f.Name)
		}
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return nil, util.NewInvalidArgumentErrorf("field %q takes a number", f.Name)
		}
		if n == 0 {
			n = 0 // no "-0"
		}
		v.Value = strconv.FormatFloat(n, 'f', -1, 64)
		if len(v.Value) > MaxIssueFieldTextLength {
			return nil, util.NewInvalidArgumentErrorf("field %q takes a number", f.Name)
		}
	case IssueFieldTypeDate:
		d, err := time.Parse(time.DateOnly, raw)
		if err != nil {
			return nil, util.NewInvalidArgumentErrorf("field %q takes a date as YYYY-MM-DD", f.Name)
		}
		v.Value = d.Format(time.DateOnly)
	default:
		return nil, util.NewInvalidArgumentErrorf("unknown field type")
	}
	return v, nil
}

// IssueTypeFieldsChange is the data of a CommentTypeIssueTypeFields comment, stored as JSON in its Content: the
// names, at the time of the change, of the old and new type (if the type changed) and of the fields whose values
// changed.
type IssueTypeFieldsChange struct {
	TypeChanged bool     `json:"type_changed,omitempty"`
	FromType    string   `json:"from_type,omitempty"`
	ToType      string   `json:"to_type,omitempty"`
	Fields      []string `json:"fields,omitempty"`
}

// IssueTypeFieldsChange decodes Content; garbage gives the zero value.
func (c *Comment) IssueTypeFieldsChange() (change IssueTypeFieldsChange) {
	_ = json.Unmarshal([]byte(c.Content), &change)
	return change
}

// ChangeIssueTypeAndFields sets the issue's type (typeID nil = unchanged, 0 = none) and the values of the fields in
// values (field ID → value as NormalizeValue takes it, "" removes the value), among the types and fields of the
// issue's repository's owner ownerID, in one transaction. The type and fields are locked and read again in it, so a
// type, field or option deleted after the caller checked them is refused (invalid argument) and leaves nothing
// behind. Unless the issue is new (created in the caller's transaction), a change bumps the issue's updated time and
// adds a timeline comment by doer. It returns whether anything changed. The caller checks the issue is no pull
// request and the doer may write it.
func ChangeIssueTypeAndFields(ctx context.Context, doer *user_model.User, issue *Issue, ownerID int64, typeID *int64, values map[int64]string, isNew bool) (changed bool, err error) {
	if typeID == nil && len(values) == 0 {
		return false, nil
	}
	err = db.WithTx(ctx, func(ctx context.Context) error {
		e := db.GetEngine(ctx)
		// every lock first, so that the reads below see the rows as committed by whoever held them before (on MySQL,
		// REPEATABLE READ takes its snapshot at the first plain read). The repository row comes first: a transfer
		// writes it and then, in DropForeignIssueTypesAndFields, reads the type and field rows (shared locks on
		// MySQL) and writes the issues, so locking a type or field before the repository could deadlock with it.
		// Then type, fields and issue, as DeleteIssueType (type, then issues).
		if _, err := db.Exec(ctx, "UPDATE repository SET owner_id = owner_id WHERE id = ?", issue.RepoID); err != nil {
			return err
		}
		if typeID != nil && *typeID != 0 {
			if err := lockRows(ctx, "issue_type", ownerID, []int64{*typeID}); err != nil {
				return err
			}
		}
		fieldIDs := make([]int64, 0, len(values))
		for id := range values {
			fieldIDs = append(fieldIDs, id)
		}
		slices.Sort(fieldIDs)
		if err := lockRows(ctx, "issue_field", ownerID, fieldIDs); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, "UPDATE issue SET type_id = type_id WHERE id = ?", issue.ID); err != nil {
			return err
		}
		// the types and fields are the owner's: a transfer that committed meanwhile leaves none of the old one's
		var repoOwnerID int64
		if has, err := e.Table("repository").Where("id = ?", issue.RepoID).Cols("owner_id").Get(&repoOwnerID); err != nil {
			return err
		} else if !has || repoOwnerID != ownerID {
			return util.NewInvalidArgumentErrorf("the repository is no longer owned by organization %d", ownerID)
		}

		row := new(Issue)
		if has, err := e.ID(issue.ID).Cols("type_id").Get(row); err != nil {
			return err
		} else if !has {
			return util.NewNotExistErrorf("issue does not exist")
		}
		issue.TypeID = row.TypeID
		var change IssueTypeFieldsChange
		if typeID != nil && *typeID != row.TypeID {
			change.TypeChanged = true
			if *typeID != 0 {
				t, err := GetIssueType(ctx, ownerID, *typeID)
				if err != nil {
					if errors.Is(err, util.ErrNotExist) {
						return util.NewInvalidArgumentErrorf("issue type %d does not exist", *typeID)
					}
					return err
				}
				change.ToType = t.Name
			}
			if row.TypeID != 0 {
				old := new(IssueType)
				if _, err := e.ID(row.TypeID).Get(old); err != nil {
					return err
				}
				change.FromType = old.Name
			}
		}

		fields := []*IssueField{}
		if len(fieldIDs) > 0 {
			var err error
			if fields, err = findIssueFields(ctx, builder.Eq{"org_id": ownerID}.And(builder.In("id", fieldIDs))); err != nil {
				return err
			}
			if len(fields) != len(fieldIDs) {
				return util.NewInvalidArgumentErrorf("issue field does not exist")
			}
		}
		stored := make(map[int64]*IssueFieldValue, len(fields))
		if len(fields) > 0 {
			rows := make([]*IssueFieldValue, 0, len(fields))
			if err := db.GetEngine(ctx).Where("issue_id = ?", issue.ID).In("field_id", fieldIDs).Find(&rows); err != nil {
				return err
			}
			for _, v := range rows {
				stored[v.FieldID] = v
			}
		}
		for _, f := range fields { // by name, for the comment
			old := stored[f.ID]
			if strings.TrimSpace(values[f.ID]) == "" {
				if old == nil {
					continue
				}
				if _, err := e.ID(old.ID).Delete(new(IssueFieldValue)); err != nil {
					return err
				}
			} else {
				v, err := f.NormalizeValue(values[f.ID])
				if err != nil {
					return err
				}
				v.IssueID = issue.ID
				if old == nil {
					// the field's row lock makes a concurrent first value of the same field wait, so this can't
					// collide on the unique key
					if err := db.Insert(ctx, v); err != nil {
						return err
					}
				} else if old.OptionID == v.OptionID && old.Value == v.Value {
					continue
				} else if _, err := e.ID(old.ID).Cols("option_id", "value").Update(v); err != nil {
					return err
				}
			}
			change.Fields = append(change.Fields, f.Name)
		}

		if !change.TypeChanged && len(change.Fields) == 0 {
			return nil
		}
		changed = true
		if change.TypeChanged {
			issue.TypeID, issue.Type = *typeID, nil
		}
		issue.FieldValues = nil
		if isNew {
			if change.TypeChanged {
				_, err := e.ID(issue.ID).Cols("type_id").NoAutoTime().Update(issue)
				return err
			}
			return nil
		}
		issue.UpdatedUnix = timeutil.TimeStampNow()
		if _, err := e.ID(issue.ID).Cols("type_id", "updated_unix").NoAutoTime().Update(issue); err != nil {
			return err
		}
		content, err := json.Marshal(change)
		if err != nil {
			return err
		}
		if err := issue.LoadRepo(ctx); err != nil {
			return err
		}
		_, err = CreateComment(ctx, &CreateCommentOptions{
			Type: CommentTypeIssueTypeFields, Doer: doer, Repo: issue.Repo, Issue: issue, Content: string(content),
		})
		return err
	})
	return changed, err
}

// FilterIssueIDsByType returns the issues of ids that have the type typeID (and, if set, that state), in the order of
// ids, with one query per MaxQueryParameters IDs.
func FilterIssueIDsByType(ctx context.Context, ids []int64, typeID int64, isClosed optional.Option[bool]) ([]int64, error) {
	match := make(container.Set[int64], len(ids))
	for chunk := range slices.Chunk(ids, MaxQueryParameters) {
		var found []int64
		sess := db.GetEngine(ctx).Table("issue").Where("type_id = ?", typeID).In("id", chunk)
		if isClosed.Has() {
			sess.And("is_closed = ?", isClosed.ValueOrZeroValue())
		}
		if err := sess.Cols("id").Find(&found); err != nil {
			return nil, err
		}
		match.AddMultiple(found...)
	}
	return slices.DeleteFunc(ids, func(id int64) bool { return !match.Contains(id) }), nil
}

// LoadIssueType loads the issue's type, if it has one.
func (issue *Issue) LoadIssueType(ctx context.Context) error {
	if issue.TypeID == 0 || issue.Type != nil {
		return nil
	}
	t := new(IssueType)
	has, err := db.GetEngine(ctx).ID(issue.TypeID).Get(t)
	if err != nil {
		return err
	} else if has {
		issue.Type = t
	}
	return nil
}

// LoadFieldValues loads the issue's field values, with their fields and options, in the fields' name order, unless
// they are loaded.
func (issue *Issue) LoadFieldValues(ctx context.Context) error {
	if issue.FieldValues != nil {
		return nil
	}
	return IssueList{issue}.LoadFieldValues(ctx)
}

// LoadIssueTypes loads the types of the issues, with one query.
func (issues IssueList) LoadIssueTypes(ctx context.Context) error {
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		if issue.TypeID != 0 && issue.Type == nil {
			ids = append(ids, issue.TypeID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	types := make(map[int64]*IssueType, len(ids))
	if err := db.GetEngine(ctx).In("id", container.SetOf(ids...).Values()).Find(&types); err != nil {
		return err
	}
	for _, issue := range issues {
		if issue.Type == nil {
			issue.Type = types[issue.TypeID]
		}
	}
	return nil
}

// LoadFieldValues loads the field values of the issues that have none loaded, with one query per table.
func (issues IssueList) LoadFieldValues(ctx context.Context) error {
	byID := make(map[int64]*Issue, len(issues))
	for _, issue := range issues {
		if issue.FieldValues == nil {
			byID[issue.ID] = issue
			issue.FieldValues = []*IssueFieldValue{}
		}
	}
	if len(byID) == 0 {
		return nil
	}
	values := make([]*IssueFieldValue, 0, len(byID))
	if err := db.GetEngine(ctx).In("issue_id", slices.Collect(maps.Keys(byID))).Find(&values); err != nil {
		return err
	}
	if len(values) == 0 {
		return nil
	}
	fieldIDs := make([]int64, 0, len(values))
	optionIDs := make([]int64, 0, len(values))
	for _, v := range values {
		fieldIDs = append(fieldIDs, v.FieldID)
		if v.OptionID != 0 {
			optionIDs = append(optionIDs, v.OptionID)
		}
	}
	fields := make(map[int64]*IssueField, len(fieldIDs))
	if err := db.GetEngine(ctx).In("id", container.SetOf(fieldIDs...).Values()).Find(&fields); err != nil {
		return err
	}
	options := make(map[int64]*IssueFieldOption, len(optionIDs))
	if len(optionIDs) > 0 {
		if err := db.GetEngine(ctx).In("id", optionIDs).Find(&options); err != nil {
			return err
		}
	}
	for _, v := range values {
		if v.Field = fields[v.FieldID]; v.Field != nil {
			v.Option = options[v.OptionID]
			byID[v.IssueID].FieldValues = append(byID[v.IssueID].FieldValues, v)
		}
	}
	for _, issue := range byID {
		slices.SortFunc(issue.FieldValues, func(a, b *IssueFieldValue) int { return strings.Compare(a.Field.LowerName, b.Field.LowerName) })
	}
	return nil
}
