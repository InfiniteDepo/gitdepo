// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// Project groups repositories of an organization: `org/project/repo`
// swagger:model
type Project struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	FullName    string `json:"full_name"`
	Description string `json:"description"`
	HTMLURL     string `json:"html_url"`
	// swagger:strfmt date-time
	Created time.Time `json:"created_at"`
	// swagger:strfmt date-time
	Updated time.Time `json:"updated_at"`
}

// ProjectMeta is the project of a repository
type ProjectMeta struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	HTMLURL  string `json:"html_url"`
}

// CreateProjectOption options for creating a project
type CreateProjectOption struct {
	// required: true
	Name        string `json:"name" binding:"Required"`
	Description string `json:"description"`
}

// EditProjectOption options for editing a project; only the fields that are set change
type EditProjectOption struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
}

// TransferProjectOption options for moving a project to another organization
type TransferProjectOption struct {
	// name of the organization the project moves to
	// required: true
	NewOrg string `json:"new_org" binding:"Required"`
	// list what the move would do without moving anything
	DryRun bool `json:"dry_run"`
	// must be true to move the project (not needed for a dry run)
	Confirm bool `json:"confirm"`
}

// ProjectTransferRule is a project branch rule whose allow-lists lose teams and users in the move
type ProjectTransferRule struct {
	RuleName     string   `json:"rule_name"`
	DroppedTeams []string `json:"dropped_teams"`
	DroppedUsers []string `json:"dropped_users"`
}

// ProjectTransferConflict is one reason a project can't move
type ProjectTransferConflict struct {
	// name_taken, repo_busy, approval_rule, quota or storage_taken
	Kind string `json:"kind"`
	// the project, repository or "branch rule/approval rule" concerned
	Name string `json:"name"`
}

// ProjectTransferPreview lists what moving a project to another organization does (or did)
type ProjectTransferPreview struct {
	Project *Project `json:"project"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	// repositories that move with the project, trashed ones included
	Repositories []string `json:"repositories"`
	// teams of the old organization whose link to the project is removed
	LinkedTeams []string               `json:"linked_teams"`
	BranchRules []*ProjectTransferRule `json:"branch_rules"`
	// the project's access tokens, revoked
	RevokedTokens []string `json:"revoked_tokens"`
	// the repositories' own access tokens, deleted ("repository: token")
	DeletedRepoTokens []string `json:"deleted_repo_tokens"`
	// collaborators who are members of the new organization, removed ("repository: user")
	RemovedCollaborators []string `json:"removed_collaborators"`
	// the project's storage share in the new organization; empty when it keeps its share
	NewShare string `json:"new_share"`
	// repositories whose git data is copied to the new share after the move, a few at a time
	StorageMoves []string `json:"storage_moves"`
	// what the old organization defines for all its repositories, which stops applying to these
	OldOrgCounts map[string]int64 `json:"old_org_counts"`
	// what the project owns and takes along
	MovedCounts map[string]int64           `json:"moved_counts"`
	Conflicts   []*ProjectTransferConflict `json:"conflicts"`
}
