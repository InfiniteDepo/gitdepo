// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"forgejo.org/modules/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxCommitFiles is the most files one commit changes.
	maxCommitFiles = 100
	// maxCommitBytes is the most content one commit writes.
	maxCommitBytes = 10 << 20
	// maxCommitAnswer caps the change-files answer, which holds every file's content as base64.
	maxCommitAnswer = 24 << 20
)

// commitSlots bounds the commits this process builds at once: each holds up to maxCommitBytes several times over.
var commitSlots = make(chan struct{}, 4)

// validCommitPath refuses a path git or the API would refuse with an internal error.
func validCommitPath(p string) bool {
	return p == "" || !strings.HasPrefix(p, "/") && !slices.Contains(strings.Split(p, "/"), "..")
}

type (
	branchCreateIn struct {
		repoRef
		Name string `json:"name" jsonschema:"the new branch"`
		From string `json:"from,omitempty" jsonschema:"branch, tag or commit to start from (default: the default branch)"`
	}
	branchIn struct {
		repoRef
		Name string `json:"name" jsonschema:"the branch"`
	}
	fileChange struct {
		Operation     string  `json:"operation" jsonschema:"create, update or delete"`
		Path          string  `json:"path" jsonschema:"the file path"`
		FromPath      string  `json:"from_path,omitempty" jsonschema:"update only: the current path, to move the file to path"`
		Content       *string `json:"content,omitempty" jsonschema:"create and update: the new content as UTF-8 text"`
		ContentBase64 string  `json:"content_base64,omitempty" jsonschema:"create and update: the new content as base64, for binary files (instead of content)"`
		SHA           string  `json:"sha,omitempty" jsonschema:"update and delete: the file's current blob SHA (from git_tree_list)"`
	}
	commitIn struct {
		repoRef
		Branch    string       `json:"branch,omitempty" jsonschema:"the branch to commit to (default: the default branch)"`
		NewBranch string       `json:"new_branch,omitempty" jsonschema:"commit to this new branch, started from branch"`
		Message   string       `json:"message" jsonschema:"the commit message"`
		Files     []fileChange `json:"files" jsonschema:"the changes, 1 to 100 files and at most 10 MiB of content"`
	}
	tagCreateIn struct {
		repoRef
		Name    string `json:"name" jsonschema:"the new tag"`
		Target  string `json:"target,omitempty" jsonschema:"branch or commit to tag (default: the default branch)"`
		Message string `json:"message,omitempty" jsonschema:"a message makes an annotated tag"`
	}
	prCreateIn struct {
		repoRef
		Head  string `json:"head" jsonschema:"the branch to merge, or owner:branch for a fork"`
		Base  string `json:"base,omitempty" jsonschema:"the branch to merge into (default: from the branching model, else the default branch)"`
		Title string `json:"title" jsonschema:"the title"`
		Body  string `json:"body,omitempty" jsonschema:"the description, in Markdown"`
	}
	prUpdateIn struct {
		prIn
		Title string  `json:"title,omitempty" jsonschema:"a new title"`
		Body  *string `json:"body,omitempty" jsonschema:"a new description, in Markdown"`
		Base  string  `json:"base,omitempty" jsonschema:"a new branch to merge into"`
		State string  `json:"state,omitempty" jsonschema:"open or closed"`
	}
	prCommentIn struct {
		prIn
		Body string `json:"body" jsonschema:"the comment, in Markdown"`
	}
	reviewComment struct {
		Path        string `json:"path" jsonschema:"the file path"`
		Body        string `json:"body" jsonschema:"the comment, in Markdown"`
		NewPosition int64  `json:"new_position,omitempty" jsonschema:"line in the new file (0 for a line of the old file)"`
		OldPosition int64  `json:"old_position,omitempty" jsonschema:"line in the old file (0 for a line of the new file)"`
	}
	prReviewIn struct {
		prIn
		Event    string          `json:"event" jsonschema:"approve, request_changes or comment"`
		Body     string          `json:"body,omitempty" jsonschema:"the review's summary, in Markdown"`
		CommitID string          `json:"commit_id,omitempty" jsonschema:"the head commit reviewed; required to approve"`
		Comments []reviewComment `json:"comments,omitempty" jsonschema:"inline comments"`
	}
	prMergeIn struct {
		prIn
		Method       string `json:"method,omitempty" jsonschema:"merge (default), rebase, rebase-merge, squash or fast-forward-only"`
		Title        string `json:"title,omitempty" jsonschema:"the merge commit's title"`
		Message      string `json:"message,omitempty" jsonschema:"the merge commit's message"`
		HeadCommitID string `json:"head_commit_id,omitempty" jsonschema:"the head commit you checked: the merge is refused if the head moved since"`
		DeleteBranch bool   `json:"delete_branch,omitempty" jsonschema:"delete the head branch after the merge"`
	}
	taskCreateIn struct {
		prIn
		Content   string `json:"content" jsonschema:"the task, at most 255 characters"`
		CommentID int64  `json:"comment_id,omitempty" jsonschema:"a comment of the pull request the task comes from"`
	}
	taskIn struct {
		prIn
		TaskID int64 `json:"task_id" jsonschema:"the task (from pr_tasks_list)"`
	}
	rulesFileIn struct {
		repoRef
		Content string `json:"content,omitempty" jsonschema:"a draft of the file to check, at most 256 KiB"`
		Ref     string `json:"ref,omitempty" jsonschema:"check the file a pull request into this branch would follow (default: the default branch)"`
	}
	statusSetIn struct {
		repoRef
		SHA         string `json:"sha" jsonschema:"the commit SHA"`
		State       string `json:"state" jsonschema:"pending, success, error, failure or warning"`
		Context     string `json:"context,omitempty" jsonschema:"the status's name, e.g. ci/build; a new state of the same context replaces the old one"`
		Description string `json:"description,omitempty" jsonschema:"a short description"`
		TargetURL   string `json:"target_url,omitempty" jsonschema:"a link to the build"`
	}
)

var reviewEvents = map[string]string{"approve": "APPROVED", "request_changes": "REQUEST_CHANGES", "comment": "COMMENT"}

// changeFiles is the change-files body of a commit, after the caps.
func (in commitIn) changeFiles() (map[string]any, error) {
	if len(in.Files) == 0 || len(in.Files) > maxCommitFiles {
		return nil, fmt.Errorf("a commit changes 1 to %d files", maxCommitFiles)
	}
	if strings.TrimSpace(in.Message) == "" {
		return nil, errors.New("message is required")
	}
	files := make([]map[string]string, 0, len(in.Files))
	total := 0
	for _, f := range in.Files {
		switch f.Operation {
		case "create", "update", "delete":
		default:
			return nil, fmt.Errorf("%s: operation is create, update or delete", f.Path)
		}
		if f.Path == "" || !validCommitPath(f.Path) || !validCommitPath(f.FromPath) {
			return nil, fmt.Errorf("%q: a path is relative to the repository root, without .. segments", f.Path)
		}
		var content []byte
		switch {
		case f.Content != nil && f.ContentBase64 != "":
			return nil, fmt.Errorf("%s: content and content_base64 exclude each other", f.Path)
		case f.Content != nil:
			content = []byte(*f.Content)
		case f.ContentBase64 != "":
			var err error
			if content, err = base64.StdEncoding.DecodeString(f.ContentBase64); err != nil {
				return nil, fmt.Errorf("%s: content_base64 is not base64", f.Path)
			}
		}
		if f.Operation == "delete" && (f.Content != nil || f.ContentBase64 != "") {
			return nil, fmt.Errorf("%s: a delete has no content", f.Path)
		}
		if total += len(content); total > maxCommitBytes {
			return nil, errors.New("a commit writes at most 10 MiB")
		}
		files = append(files, map[string]string{
			"operation": f.Operation,
			"path":      f.Path,
			"from_path": f.FromPath,
			"sha":       f.SHA,
			"content":   base64.StdEncoding.EncodeToString(content),
		})
	}
	return map[string]any{"branch": in.Branch, "new_branch": in.NewBranch, "message": in.Message, "files": files}, nil
}

// pullRequest checks that number is a pull request the caller can read, before a write through the issue routes.
func (k *call) pullRequest(in prIn) error {
	_, err := k.repoObject(in.repoRef, in.pull(""), nil)
	return err
}

// addWriteTools registers the write tools. Each sends one write to a fixed API route (after reads where named), so the
// API's permission, branch protection, approval and merge checks decide it.
func addWriteTools(s *mcp.Server, c *caller) {
	add(s, c, "pr_tasks_list", "List the tasks of a pull request.", repoScope, func(k *call, in prIn) (any, error) {
		body, err := k.repoObject(in.repoRef, in.pull("/tasks"), nil)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": body}, nil
	})

	// a POST of the API, so it needs write:repository, but it only reads
	add(s, c, "rules_file_validate", "Check a rules file (.gitdepo/rules.yaml): a draft given as content, or the file a pull request into ref would follow.", repoWriteScope, func(k *call, in rulesFileIn) (any, error) {
		if in.Content != "" && in.Ref != "" {
			return nil, errors.New("content and ref exclude each other")
		}
		p, err := k.repoPath(in.repoRef, "/rules-file/validate")
		if err != nil {
			return nil, err
		}
		return k.postRead(p, map[string]string{"content": in.Content, "ref": in.Ref})
	})

	addWrite(s, c, "git_branch_create", "Create a branch.", false, repoWriteScope, func(k *call, in branchCreateIn) (any, error) {
		return k.repoSend(http.MethodPost, in.repoRef, "/branches", map[string]string{"new_branch_name": in.Name, "old_ref_name": in.From})
	})
	addWrite(s, c, "git_branch_delete", "Delete a branch.", true, repoWriteScope, func(k *call, in branchIn) (any, error) {
		if strings.Trim(in.Name, "/") == "" {
			return nil, errors.New("name is required")
		}
		return k.repoSend(http.MethodDelete, in.repoRef, "/branches/"+escapePath(in.Name), nil)
	})
	addWrite(s, c, "git_commit_create", "Commit changes of up to 100 files and 10 MiB to a branch, or to a new branch.", false, repoWriteScope, func(k *call, in commitIn) (any, error) {
		select {
		case commitSlots <- struct{}{}:
			defer func() { <-commitSlots }()
		default:
			return nil, &apiError{status: http.StatusServiceUnavailable, message: "busy: too many commits at once, retry shortly"}
		}
		body, err := in.changeFiles()
		if err != nil {
			return nil, err
		}
		p, err := k.repoPath(in.repoRef, "/contents")
		if err != nil {
			return nil, err
		}
		answer, err := k.send(http.MethodPost, p, body, maxCommitAnswer)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(answer, truncatedAnswer) {
			return answer, nil
		}
		// the commit and the files' paths and blobs, without their content
		var res struct {
			Commit rawJSON `json:"commit"`
			Files  []*struct {
				Path string `json:"path"`
				SHA  string `json:"sha"`
			} `json:"files"`
		}
		if err := json.Unmarshal(answer, &res); err != nil {
			return nil, errors.New("unexpected answer")
		}
		files := make([]any, 0, len(res.Files))
		for _, f := range res.Files {
			if f != nil { // a deleted file
				files = append(files, f)
			}
		}
		return map[string]any{"commit": res.Commit, "files": files}, nil
	})
	addWrite(s, c, "git_tag_create", "Create a tag.", false, repoWriteScope, func(k *call, in tagCreateIn) (any, error) {
		return k.repoSend(http.MethodPost, in.repoRef, "/tags", map[string]string{"tag_name": in.Name, "target": in.Target, "message": in.Message})
	})

	addWrite(s, c, "pr_create", "Open a pull request.", false, repoWriteScope, func(k *call, in prCreateIn) (any, error) {
		return k.repoSend(http.MethodPost, in.repoRef, "/pulls", map[string]string{"head": in.Head, "base": in.Base, "title": in.Title, "body": in.Body})
	})
	addWrite(s, c, "pr_update", "Change a pull request's title, description or target branch, or close or reopen it.", false, repoWriteScope, func(k *call, in prUpdateIn) (any, error) {
		body := map[string]any{}
		if in.Title != "" {
			body["title"] = in.Title
		}
		if in.Body != nil {
			body["body"] = *in.Body
		}
		if in.Base != "" {
			body["base"] = in.Base
		}
		if in.State != "" {
			if in.State != "open" && in.State != "closed" {
				return nil, errors.New("state is open or closed")
			}
			body["state"] = in.State
		}
		if len(body) == 0 {
			return nil, errors.New("nothing to change")
		}
		return k.repoSend(http.MethodPatch, in.repoRef, in.pull(""), body)
	})
	addWrite(s, c, "pr_comment", "Comment on a pull request.", false, issueWriteScope, func(k *call, in prCommentIn) (any, error) {
		if err := k.pullRequest(in.prIn); err != nil {
			return nil, err
		}
		return k.repoSend(http.MethodPost, in.repoRef, "/issues/"+strconv.FormatInt(in.Number, 10)+"/comments", map[string]string{"body": in.Body})
	})
	addWrite(s, c, "pr_review", "Review a pull request: approve, request changes or comment, with optional inline comments.", false, repoWriteScope, func(k *call, in prReviewIn) (any, error) {
		event, ok := reviewEvents[in.Event]
		if !ok {
			return nil, errors.New("event is approve, request_changes or comment")
		}
		if event == "APPROVED" && in.CommitID == "" {
			return nil, errors.New("commit_id is required to approve: the head you reviewed")
		}
		comments := make([]map[string]any, 0, len(in.Comments))
		for _, cm := range in.Comments {
			comments = append(comments, map[string]any{"path": cm.Path, "body": cm.Body, "new_position": cm.NewPosition, "old_position": cm.OldPosition})
		}
		return k.repoSend(http.MethodPost, in.repoRef, in.pull("/reviews"), map[string]any{"event": event, "body": in.Body, "commit_id": in.CommitID, "comments": comments})
	})
	addWrite(s, c, "pr_merge", "Merge a pull request now. Branch protection, approvals, code owners, status checks and every other merge rule apply; pr_merge_check tells what prevents it.", false, repoWriteScope, func(k *call, in prMergeIn) (any, error) {
		method := in.Method
		switch method {
		case "":
			method = "merge"
		case "merge", "rebase", "rebase-merge", "squash", "fast-forward-only":
		default:
			return nil, errors.New("method is merge, rebase, rebase-merge, squash or fast-forward-only")
		}
		if in.HeadCommitID == "" {
			// a push between the review and the merge must never be merged unreviewed
			return nil, errors.New("head_commit_id is required: the head you checked")
		}
		// never force_merge (an admin's override of the rules) nor manually-merged
		return k.repoSend(http.MethodPost, in.repoRef, in.pull("/merge"), map[string]any{
			"Do": method, "MergeTitleField": in.Title, "MergeMessageField": in.Message,
			"head_commit_id": in.HeadCommitID, "delete_branch_after_merge": in.DeleteBranch,
		})
	})
	addWrite(s, c, "pr_task_create", "Add a task to a pull request.", false, repoWriteScope, func(k *call, in taskCreateIn) (any, error) {
		return k.repoSend(http.MethodPost, in.repoRef, in.pull("/tasks"), map[string]any{"content": in.Content, "comment_id": in.CommentID})
	})
	addWrite(s, c, "pr_task_resolve", "Mark a task of a pull request as done.", false, repoWriteScope, func(k *call, in taskIn) (any, error) {
		return k.repoSend(http.MethodPatch, in.repoRef, in.pull("/tasks/"+strconv.FormatInt(in.TaskID, 10)), map[string]string{"status": "done"})
	})

	addWrite(s, c, "build_status_set", "Set a build status of a commit.", false, repoWriteScope, func(k *call, in statusSetIn) (any, error) {
		if in.SHA == "" {
			return nil, errors.New("sha is required")
		}
		return k.repoSend(http.MethodPost, in.repoRef, "/statuses/"+url.PathEscape(in.SHA), map[string]string{
			"state": in.State, "context": in.Context, "description": in.Description, "target_url": in.TargetURL,
		})
	})
}
