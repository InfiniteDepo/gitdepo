// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issues

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"forgejo.org/models/db"
	"forgejo.org/modules/label"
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
// number in its shortest form, a date as YYYY-MM-DD).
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

func checkName(what, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > MaxIssueTypeNameLength || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", util.NewInvalidArgumentErrorf("%s name must be 1 to %d characters without control characters", what, MaxIssueTypeNameLength)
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
	if t.Color != "" {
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
			_, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": t.OrgID, "id": t.ID}).Cols("name", "lower_name", "icon", "color").Update(t)
			return err
		}
		if n, err := db.GetEngine(ctx).Where("org_id = ?", t.OrgID).Count(new(IssueType)); err != nil {
			return err
		} else if n >= MaxIssueTypesPerOrg {
			return util.NewInvalidArgumentErrorf("an organization has at most %d issue types", MaxIssueTypesPerOrg)
		}
		return db.Insert(ctx, t)
	})
}

// DeleteIssueType deletes the organization's issue type id; its issues have no type afterwards.
func DeleteIssueType(ctx context.Context, orgID, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		n, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": orgID, "id": id}).Delete(new(IssueType))
		if err != nil {
			return err
		} else if n == 0 {
			return util.NewNotExistErrorf("issue type does not exist")
		}
		_, err = db.GetEngine(ctx).Exec("UPDATE issue SET type_id = 0 WHERE type_id = ?", id)
		return err
	})
}

// GetIssueFieldsByOrgID returns the organization's fields by name, with their options.
func GetIssueFieldsByOrgID(ctx context.Context, orgID int64) ([]*IssueField, error) {
	fields := make([]*IssueField, 0, 8)
	if err := db.GetEngine(ctx).Where("org_id = ?", orgID).Asc("lower_name").Find(&fields); err != nil || len(fields) == 0 {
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
		} else {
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
			return saveFieldOptions(ctx, f, stored.Options)
		}
		return saveFieldOptions(ctx, f, nil)
	})
}

func saveFieldOptions(ctx context.Context, f *IssueField, stored []*IssueFieldOption) error {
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
				return util.NewInvalidArgumentErrorf("option %d is not an option of this field", o.ID)
			}
		} else if s := byName[o.LowerName]; s != nil && !kept[s.ID] {
			o.ID = s.ID
		}
		if o.ID != 0 {
			if kept[o.ID] {
				return util.NewInvalidArgumentErrorf("option %d is listed twice", o.ID)
			}
			kept[o.ID] = true
		}
	}
	// deletes and renames first, so a name can move from one option to another
	for _, s := range stored {
		if !kept[s.ID] {
			if _, err := e.ID(s.ID).Delete(new(IssueFieldOption)); err != nil {
				return err
			}
			if _, err := e.Where("option_id = ?", s.ID).Delete(new(IssueFieldValue)); err != nil {
				return err
			}
		} else if _, err := e.ID(s.ID).Cols("lower_name").Update(&IssueFieldOption{LowerName: "\x01" + strconv.FormatInt(s.ID, 10)}); err != nil {
			// a temporary name no option has (no control characters), so the renames below can't collide
			return err
		}
	}
	for i, o := range f.Options {
		o.FieldID = f.ID
		o.Sort = i
		if o.ID != 0 {
			if _, err := e.ID(o.ID).Cols("name", "lower_name", "sort").Update(o); err != nil {
				return err
			}
		} else if err := db.Insert(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// DeleteIssueField deletes the organization's field id with its options and values.
func DeleteIssueField(ctx context.Context, orgID, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		n, err := db.GetEngine(ctx).Where(builder.Eq{"org_id": orgID, "id": id}).Delete(new(IssueField))
		if err != nil {
			return err
		} else if n == 0 {
			return util.NewNotExistErrorf("issue field does not exist")
		}
		return db.DeleteBeans(ctx, &IssueFieldOption{FieldID: id}, &IssueFieldValue{FieldID: id})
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
func DropForeignIssueTypesAndFields(ctx context.Context, repoID, ownerID int64) error {
	if _, err := db.GetEngine(ctx).Exec(`UPDATE issue SET type_id = 0 WHERE repo_id = ? AND type_id <> 0 AND NOT EXISTS (
		SELECT 1 FROM issue_type WHERE issue_type.id = issue.type_id AND issue_type.org_id = ?)`, repoID, ownerID); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Exec(`DELETE FROM issue_field_value WHERE issue_id IN (SELECT id FROM issue WHERE repo_id = ?) AND NOT EXISTS (
		SELECT 1 FROM issue_field WHERE issue_field.id = issue_field_value.field_id AND issue_field.org_id = ?)`, repoID, ownerID)
	return err
}

// NormalizeValue checks raw as a value of the field and returns it in its stored form. A field must have its
// options loaded.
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
		if utf8.RuneCountInString(raw) > MaxIssueFieldTextLength || !utf8.ValidString(raw) || strings.ContainsFunc(raw, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return nil, util.NewInvalidArgumentErrorf("field %q takes at most %d characters without control characters", f.Name, MaxIssueFieldTextLength)
		}
		v.Value = raw
	case IssueFieldTypeNumber:
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return nil, util.NewInvalidArgumentErrorf("field %q takes a number", f.Name)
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

// SetIssueTypeID sets the issue's type (0 = none). The caller checks the type is of the repository's owner.
func SetIssueTypeID(ctx context.Context, issue *Issue, typeID int64) error {
	issue.TypeID = typeID
	issue.Type = nil
	_, err := db.GetEngine(ctx).ID(issue.ID).Cols("type_id").NoAutoTime().Update(issue)
	return err
}

// SetIssueFieldValues stores the values (normalized by NormalizeValue) and removes the values of the fields in
// clear, in one transaction.
func SetIssueFieldValues(ctx context.Context, issueID int64, values []*IssueFieldValue, clear []int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		e := db.GetEngine(ctx)
		if len(clear) > 0 {
			if _, err := e.Where("issue_id = ?", issueID).In("field_id", clear).Delete(new(IssueFieldValue)); err != nil {
				return err
			}
		}
		for _, v := range values {
			v.IssueID = issueID
			n, err := e.Where(builder.Eq{"issue_id": issueID, "field_id": v.FieldID}).Cols("option_id", "value").Update(v)
			if err != nil {
				return err
			} else if n == 0 {
				if err := db.Insert(ctx, v); err != nil {
					return err
				}
			}
		}
		return nil
	})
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

// LoadFieldValues loads the issue's field values, with their fields and options, in the fields' name order.
func (issue *Issue) LoadFieldValues(ctx context.Context) error {
	values := make([]*IssueFieldValue, 0, 4)
	if err := db.GetEngine(ctx).Where("issue_id = ?", issue.ID).Find(&values); err != nil {
		return err
	}
	issue.FieldValues = values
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
	if err := db.GetEngine(ctx).In("id", fieldIDs).Find(&fields); err != nil {
		return err
	}
	options := make(map[int64]*IssueFieldOption, len(optionIDs))
	if len(optionIDs) > 0 {
		if err := db.GetEngine(ctx).In("id", optionIDs).Find(&options); err != nil {
			return err
		}
	}
	issue.FieldValues = values[:0]
	for _, v := range values {
		if v.Field = fields[v.FieldID]; v.Field != nil {
			v.Option = options[v.OptionID]
			issue.FieldValues = append(issue.FieldValues, v)
		}
	}
	slices.SortFunc(issue.FieldValues, func(a, b *IssueFieldValue) int { return strings.Compare(a.Field.LowerName, b.Field.LowerName) })
	return nil
}
