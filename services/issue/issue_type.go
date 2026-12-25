// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issue

import (
	"context"
	"errors"
	"strings"

	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/util"
	notify_service "forgejo.org/services/notify"
)

// TypeAndFields is a checked change of an issue's type and field values.
type TypeAndFields struct {
	ownerID int64
	typeID  *int64
	values  map[int64]string
}

// CheckIssueTypeAndFields checks a change of the type (if typeID is not nil; 0 = no type) and of the values of the
// fields in values (field ID → value, "" removes the value) of an issue of repo: only the types and fields of the
// repository's owner are accepted, and only on issues. fields are the owner's fields if the caller has them loaded
// (nil loads them). The caller checks the doer may write the issue.
func CheckIssueTypeAndFields(ctx context.Context, repo *repo_model.Repository, isPull bool, typeID *int64, values map[int64]string, fields []*issues_model.IssueField) (*TypeAndFields, error) {
	c := &TypeAndFields{ownerID: repo.OwnerID, typeID: typeID, values: values}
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
	if len(values) == 0 {
		return c, nil
	}
	if fields == nil {
		var err error
		if fields, err = issues_model.GetIssueFieldsByOrgID(ctx, repo.OwnerID); err != nil {
			return nil, err
		}
	}
	byID := make(map[int64]*issues_model.IssueField, len(fields))
	for _, f := range fields {
		if f.OrgID == repo.OwnerID {
			byID[f.ID] = f
		}
	}
	for fieldID, raw := range values {
		field := byID[fieldID]
		if field == nil {
			return nil, util.NewInvalidArgumentErrorf("issue field %d does not exist", fieldID)
		}
		if strings.TrimSpace(raw) != "" {
			if _, err := field.NormalizeValue(raw); err != nil {
				return nil, err
			}
		}
	}
	return c, nil
}

// Apply writes the checked change to the issue in one transaction (the type and fields are checked again in it,
// see issues_model.ChangeIssueTypeAndFields) and, if anything changed, notifies after the commit.
func (c *TypeAndFields) Apply(ctx context.Context, doer *user_model.User, issue *issues_model.Issue) error {
	changed, err := issues_model.ChangeIssueTypeAndFields(ctx, doer, issue, c.ownerID, c.typeID, c.values, false)
	if err != nil || !changed {
		return err
	}
	notify_service.IssueChangeTypeFields(ctx, doer, issue)
	return nil
}

// SetIssueTypeAndFields checks (CheckIssueTypeAndFields) and applies a change of the issue's type and field values.
func SetIssueTypeAndFields(ctx context.Context, doer *user_model.User, issue *issues_model.Issue, typeID *int64, values map[int64]string, fields []*issues_model.IssueField) error {
	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	c, err := CheckIssueTypeAndFields(ctx, issue.Repo, issue.IsPull, typeID, values, fields)
	if err != nil {
		return err
	}
	return c.Apply(ctx, doer, issue)
}

// ResolveIssueTypeAndFields turns a type name (nil = unchanged, "" = no type) and field values by field name into
// the IDs SetIssueTypeAndFields takes, among the types and fields of ownerID. It also returns the owner's fields if it
// loaded them.
func ResolveIssueTypeAndFields(ctx context.Context, ownerID int64, typeName *string, fields map[string]string) (*int64, map[int64]string, []*issues_model.IssueField, error) {
	var typeID *int64
	if typeName != nil {
		id := int64(0)
		if strings.TrimSpace(*typeName) != "" {
			t, err := issues_model.GetIssueTypeByName(ctx, ownerID, *typeName)
			if err != nil {
				if errors.Is(err, util.ErrNotExist) {
					return nil, nil, nil, util.NewInvalidArgumentErrorf("issue type %q does not exist", *typeName)
				}
				return nil, nil, nil, err
			}
			id = t.ID
		}
		typeID = &id
	}
	if len(fields) == 0 {
		return typeID, map[int64]string{}, nil, nil
	}
	all, err := issues_model.GetIssueFieldsByOrgID(ctx, ownerID)
	if err != nil {
		return nil, nil, nil, err
	}
	byName := make(map[string]int64, len(all))
	for _, f := range all {
		byName[f.LowerName] = f.ID
	}
	values := make(map[int64]string, len(fields))
	for name, value := range fields {
		id, ok := byName[strings.ToLower(strings.TrimSpace(name))]
		if !ok {
			return nil, nil, nil, util.NewInvalidArgumentErrorf("issue field %q does not exist", name)
		}
		if _, dup := values[id]; dup {
			return nil, nil, nil, util.NewInvalidArgumentErrorf("issue field %q is named twice", name)
		}
		values[id] = value
	}
	return typeID, values, all, nil
}
