// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package convert

import (
	issues_model "forgejo.org/models/issues"
	api "forgejo.org/modules/structs"
)

// ToIssueType converts an issue type to its API form
func ToIssueType(t *issues_model.IssueType) *api.IssueType {
	return &api.IssueType{ID: t.ID, Name: t.Name, Icon: t.Icon, Color: t.Color}
}

// ToIssueField converts a field, with its options loaded, to its API form
func ToIssueField(f *issues_model.IssueField) *api.IssueField {
	options := make([]*api.IssueFieldSelectOption, 0, len(f.Options))
	for _, o := range f.Options {
		options = append(options, &api.IssueFieldSelectOption{ID: o.ID, Name: o.Name})
	}
	return &api.IssueField{ID: f.ID, Name: f.Name, Type: f.Type, Options: options}
}

// ToIssueFieldValues converts an issue's loaded field values to their API form
func ToIssueFieldValues(values []*issues_model.IssueFieldValue) []*api.IssueFieldValue {
	res := make([]*api.IssueFieldValue, 0, len(values))
	for _, v := range values {
		res = append(res, &api.IssueFieldValue{FieldID: v.FieldID, Name: v.Field.Name, Type: v.Field.Type, Value: v.Display(), OptionID: v.OptionID})
	}
	return res
}
