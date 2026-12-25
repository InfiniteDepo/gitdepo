// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// RequiredWorkflow is a workflow file of a repository of the organization that runs on the pull requests of the
// repositories it targets, and must pass before they merge
type RequiredWorkflow struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// the repository of the organization the file is read from
	Repository string `json:"repository"`
	Path       string `json:"path"`
	// refs/heads/<branch>, refs/tags/<tag> or a full commit ID
	Ref string `json:"ref"`
	// enum: all,selected,pattern
	Target             string   `json:"target"`
	TargetRepositories []string `json:"target_repositories"`
	TargetPattern      string   `json:"target_pattern"`
	// the base branches it applies to; empty applies to every branch
	BranchPatterns []string `json:"branch_patterns"`
	// the commit status context pattern its jobs report under
	CheckContext string `json:"check_context"`
	// swagger:strfmt date-time
	Created time.Time `json:"created_at"`
}

// CreateRequiredWorkflowOption creates a required workflow
type CreateRequiredWorkflowOption struct {
	// required: true
	Name string `json:"name" binding:"Required;MaxSize(64)"`
	// required: true
	Repository string `json:"repository" binding:"Required"`
	// required: true
	Path string `json:"path" binding:"Required;MaxSize(255)"`
	// a branch, a tag (stored as refs/heads/… or refs/tags/…; a name that is both must be written that way) or a
	// full commit ID; a branch needs protection that restricts pushes and merges and covers the file, a tag needs a
	// tag protection rule
	// required: true
	Ref string `json:"ref" binding:"Required;MaxSize(255)"`
	// enum: all,selected,pattern
	Target string `json:"target"`
	// at most 1000
	TargetRepositories []string `json:"target_repositories"`
	TargetPattern      string   `json:"target_pattern" binding:"MaxSize(255)"`
	// at most 50, of at most 255 characters each
	BranchPatterns []string `json:"branch_patterns"`
}
