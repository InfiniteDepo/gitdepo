// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package pullexport exports the pull requests of a repository as one versioned JSON document and restores them
// into a restored repository, with their numbers, authors and timestamps (docs/backup-pull-requests-and-purge.md).
package pullexport

import "time"

// Format and Version name the document; Import refuses any other.
const (
	Format  = "gitdepo.pull-requests"
	Version = 1
)

// Document is a repository's pull requests. IDs are those of the exporting instance: they only link the parts of the
// document (a comment to its review, a task to its comment, a pull request to its labels) and name users.
type Document struct {
	Format       string         `json:"format"`
	Version      int            `json:"version"`
	Repository   string         `json:"repository"`
	RepositoryID int64          `json:"repository_id"`
	ObjectFormat string         `json:"object_format"`
	ExportedAt   time.Time      `json:"exported_at"`
	Users        []*User        `json:"users"`
	Labels       []*Label       `json:"labels"`
	Milestones   []*Milestone   `json:"milestones"`
	PullRequests []*PullRequest `json:"pull_requests"`
	// RefsBundle is a git bundle of refs/pull/<n>/head, holding only the objects no branch or tag reaches: the
	// branches and tags come from the repository's own backup. Empty when every head is reachable from them.
	RefsBundle []byte `json:"refs_bundle,omitempty"`
}

// User names a user the document refers to.
type User struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Label is a label of the repository or, with Org set, of its organization.
type Label struct {
	ID          int64  `json:"id"`
	Org         bool   `json:"org,omitempty"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description,omitempty"`
	Exclusive   bool   `json:"exclusive,omitempty"`
}

// Milestone is a milestone of the repository.
type Milestone struct {
	ID       int64      `json:"id"`
	Name     string     `json:"name"`
	Content  string     `json:"content,omitempty"`
	IsClosed bool       `json:"is_closed,omitempty"`
	Created  time.Time  `json:"created"`
	Deadline *time.Time `json:"deadline,omitempty"`
	Closed   *time.Time `json:"closed,omitempty"`
}

// Author is who wrote something: a user of the exporting instance, or OriginalAuthor for content migrated from
// another forge (PosterID is then the ghost user).
type Author struct {
	PosterID         int64  `json:"poster_id"`
	OriginalAuthor   string `json:"original_author,omitempty"`
	OriginalAuthorID int64  `json:"original_author_id,omitempty"`
}

// DeletedFork is the HeadRepository of a pull request whose fork no longer exists.
const DeletedFork = "(deleted)"

// PullRequest is a pull request with its timeline.
type PullRequest struct {
	Number int64 `json:"number"`
	Author
	Title       string     `json:"title"`
	Content     string     `json:"content"`
	IsClosed    bool       `json:"is_closed,omitempty"`
	IsLocked    bool       `json:"is_locked,omitempty"`
	Created     time.Time  `json:"created"`
	Updated     time.Time  `json:"updated"`
	Closed      *time.Time `json:"closed,omitempty"`
	MilestoneID int64      `json:"milestone_id,omitempty"`
	LabelIDs    []int64    `json:"label_ids,omitempty"`
	// HeadRepository is the full name of a fork the pull request came from, DeletedFork for a fork that no longer
	// exists. The restored pull request's head is kept as refs/pull/<n>/head; its head branch is the fork's when the
	// fork exists on the importing instance, never a branch of the base repository.
	HeadRepository string     `json:"head_repository,omitempty"`
	HeadBranch     string     `json:"head_branch"`
	HeadCommit     string     `json:"head_commit,omitempty"`
	BaseBranch     string     `json:"base_branch"`
	MergeBase      string     `json:"merge_base,omitempty"`
	Flow           int        `json:"flow,omitempty"`
	HasMerged      bool       `json:"has_merged,omitempty"`
	Merged         *time.Time `json:"merged,omitempty"`
	MergedCommitID string     `json:"merged_commit_id,omitempty"`
	MergerID       int64      `json:"merger_id,omitempty"`
	Comments       []*Comment `json:"comments,omitempty"`
	Reviews        []*Review  `json:"reviews,omitempty"`
	Tasks          []*Task    `json:"tasks,omitempty"`
}

// Comment is a timeline entry: a comment, an inline (code) comment with its anchor, or an event of a type Export
// keeps (exportedCommentTypes).
type Comment struct {
	ID   int64 `json:"id"`
	Type int   `json:"type"`
	Author
	Content  string    `json:"content,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	ReviewID int64     `json:"review_id,omitempty"`
	// TreePath, Line, ExtraLinesCount, CommitSHA and Patch anchor an inline comment; Invalidated marks an outdated
	// one, whose line is no longer in the diff.
	TreePath        string `json:"tree_path,omitempty"`
	Line            int64  `json:"line,omitempty"`
	ExtraLinesCount int64  `json:"extra_lines_count,omitempty"`
	CommitSHA       string `json:"commit_sha,omitempty"`
	Patch           string `json:"patch,omitempty"`
	Invalidated     bool   `json:"invalidated,omitempty"`
	ResolveDoerID   int64  `json:"resolve_doer_id,omitempty"`
	LabelID         int64  `json:"label_id,omitempty"`
	MilestoneID     int64  `json:"milestone_id,omitempty"`
	OldMilestoneID  int64  `json:"old_milestone_id,omitempty"`
	AssigneeID      int64  `json:"assignee_id,omitempty"`
	RemovedAssignee bool   `json:"removed_assignee,omitempty"`
	OldTitle        string `json:"old_title,omitempty"`
	NewTitle        string `json:"new_title,omitempty"`
	OldRef          string `json:"old_ref,omitempty"`
	NewRef          string `json:"new_ref,omitempty"`
}

// Review is a review or a review request of a user, with its state.
type Review struct {
	ID   int64 `json:"id"`
	Type int   `json:"type"`
	Author
	Content   string    `json:"content,omitempty"`
	Official  bool      `json:"official,omitempty"`
	CommitID  string    `json:"commit_id,omitempty"`
	MergeBase string    `json:"merge_base,omitempty"`
	Stale     bool      `json:"stale,omitempty"`
	Dismissed bool      `json:"dismissed,omitempty"`
	Advisory  bool      `json:"advisory,omitempty"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
}

// Task is a to-do item of a pull request, made from the comment CommentID if set.
type Task struct {
	Content    string    `json:"content"`
	CreatorID  int64     `json:"creator_id"`
	AssigneeID int64     `json:"assignee_id,omitempty"`
	CommentID  int64     `json:"comment_id,omitempty"`
	IsDone     bool      `json:"is_done,omitempty"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
}
