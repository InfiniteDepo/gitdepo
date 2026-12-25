// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issue

import (
	"context"
	"errors"
	"strings"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/util"
)

// TypeAndFields is a checked change of an issue's type and field values.
type TypeAndFields struct {
	typeID *int64
	set    []*issues_model.IssueFieldValue
	clear  []int64
}

// CheckIssueTypeAndFields checks a change of the type (if typeID is not nil; 0 = no type) and of the values of the
// fields in values (field ID → value, "" removes the value) of an issue of repo: only the types and fields of the
// repository's owner are accepted, and only on issues. The caller checks the doer may write the issue.
func CheckIssueTypeAndFields(ctx context.Context, repo *repo_model.Repository, isPull bool, typeID *int64, values map[int64]string) (*TypeAndFields, error) {
	c := &TypeAndFields{typeID: typeID}
	if typeID == nil && len(values) == 0 {
		return c, nil
	}
	if isPull {
		return nil, util.NewInvalidArgumentErrorf("issue types and fields apply to issues only")
	}
	if typeID != nil && *typeID != 0 {
		if _, err := issues_model.GetIssueType(ctx, repo.OwnerID, *typeID); err != nil {
			if errors.Is(err, util.ErrNotExist) {
				return nil, util.NewInvalidArgumentErrorf("issue type %d does not exist", *typeID)
			}
			return nil, err
		}
	}
	for fieldID, raw := range values {
		field, err := issues_model.GetIssueField(ctx, repo.OwnerID, fieldID)
		if err != nil {
			if errors.Is(err, util.ErrNotExist) {
				return nil, util.NewInvalidArgumentErrorf("issue field %d does not exist", fieldID)
			}
			return nil, err
		}
		if strings.TrimSpace(raw) == "" {
			c.clear = append(c.clear, fieldID)
			continue
		}
		v, err := field.NormalizeValue(raw)
		if err != nil {
			return nil, err
		}
		c.set = append(c.set, v)
	}
	return c, nil
}

// Apply writes the checked change to the issue, in one transaction.
func (c *TypeAndFields) Apply(ctx context.Context, issue *issues_model.Issue) error {
	if c.typeID == nil && len(c.set) == 0 && len(c.clear) == 0 {
		return nil
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if c.typeID != nil && *c.typeID != issue.TypeID {
			if err := issues_model.SetIssueTypeID(ctx, issue, *c.typeID); err != nil {
				return err
			}
		}
		return issues_model.SetIssueFieldValues(ctx, issue.ID, c.set, c.clear)
	})
}

// SetIssueTypeAndFields checks (CheckIssueTypeAndFields) and applies a change of the issue's type and field values.
func SetIssueTypeAndFields(ctx context.Context, issue *issues_model.Issue, typeID *int64, values map[int64]string) error {
	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	c, err := CheckIssueTypeAndFields(ctx, issue.Repo, issue.IsPull, typeID, values)
	if err != nil {
		return err
	}
	return c.Apply(ctx, issue)
}

// ResolveIssueTypeAndFields turns a type name (nil = unchanged, "" = no type) and field values by field name into
// the IDs SetIssueTypeAndFields takes, among the types and fields of ownerID.
func ResolveIssueTypeAndFields(ctx context.Context, ownerID int64, typeName *string, fields map[string]string) (*int64, map[int64]string, error) {
	var typeID *int64
	if typeName != nil {
		id := int64(0)
		if strings.TrimSpace(*typeName) != "" {
			t, err := issues_model.GetIssueTypeByName(ctx, ownerID, *typeName)
			if err != nil {
				if errors.Is(err, util.ErrNotExist) {
					return nil, nil, util.NewInvalidArgumentErrorf("issue type %q does not exist", *typeName)
				}
				return nil, nil, err
			}
			id = t.ID
		}
		typeID = &id
	}
	if len(fields) == 0 {
		return typeID, map[int64]string{}, nil
	}
	all, err := issues_model.GetIssueFieldsByOrgID(ctx, ownerID)
	if err != nil {
		return nil, nil, err
	}
	byName := make(map[string]int64, len(all))
	for _, f := range all {
		byName[f.LowerName] = f.ID
	}
	values := make(map[int64]string, len(fields))
	for name, value := range fields {
		id, ok := byName[strings.ToLower(strings.TrimSpace(name))]
		if !ok {
			return nil, nil, util.NewInvalidArgumentErrorf("issue field %q does not exist", name)
		}
		if _, dup := values[id]; dup {
			return nil, nil, util.NewInvalidArgumentErrorf("issue field %q is named twice", name)
		}
		values[id] = value
	}
	return typeID, values, nil
}
