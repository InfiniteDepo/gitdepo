// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

// IssueType is a type an issue of an organization's repositories can have
type IssueType struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Icon  string `json:"icon"`
	Color string `json:"color"`
}

// CreateIssueTypeOption options for creating an issue type
type CreateIssueTypeOption struct {
	// required:true
	Name string `json:"name" binding:"Required"`
	// an octicon name, such as octicon-bug
	Icon string `json:"icon"`
	// example: #e11d21
	Color string `json:"color"`
}

// EditIssueTypeOption options for editing an issue type
type EditIssueTypeOption struct {
	Name  *string `json:"name"`
	Icon  *string `json:"icon"`
	Color *string `json:"color"`
}

// IssueField is a custom field of the issues of an organization's repositories
type IssueField struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// enum: single_select,text,number,date
	Type string `json:"type"`
	// the choices of a single_select field
	Options []*IssueFieldSelectOption `json:"options"`
}

// IssueFieldSelectOption is a choice of a single_select field
type IssueFieldSelectOption struct {
	// the option's ID; leave it out to add an option
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// CreateIssueFieldOption options for creating an issue field
type CreateIssueFieldOption struct {
	// required:true
	Name string `json:"name" binding:"Required"`
	// required:true
	// enum: single_select,text,number,date
	Type    string                    `json:"type" binding:"Required"`
	Options []*IssueFieldSelectOption `json:"options"`
}

// EditIssueFieldOption options for editing an issue field. Options, when given, replace the field's options:
// options left out are deleted with their values.
type EditIssueFieldOption struct {
	Name    *string                   `json:"name"`
	Options []*IssueFieldSelectOption `json:"options"`
}

// IssueFieldValue is the value of a field on an issue
type IssueFieldValue struct {
	FieldID int64  `json:"field_id"`
	Name    string `json:"name"`
	// enum: single_select,text,number,date
	Type string `json:"type"`
	// the option's name for a single_select field, a number, a date as YYYY-MM-DD, or text
	Value string `json:"value"`
	// the option of a single_select field
	OptionID int64 `json:"option_id,omitempty"`
}
