// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	audit_model "forgejo.org/models/audit"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/private"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/services/branchworkflow"
)

// ErrRefNotAllowed: only branches (refs/heads/) and tags (refs/tags/) can be changed, and no merge queue build.
var ErrRefNotAllowed = errors.New("only refs/heads/* and refs/tags/* can be updated")

// ErrRefInvalidSHA: a SHA is not a full object ID of the repository, the object is missing, or it is of the wrong type.
type ErrRefInvalidSHA struct{ Reason string }

func (e ErrRefInvalidSHA) Error() string { return e.Reason }

// ErrRefMoved: the ref is not at the expected SHA; Current is its SHA now ("" = it doesn't exist).
type ErrRefMoved struct{ Current string }

func (e ErrRefMoved) Error() string { return "the ref is not at the expected SHA" }

// RefUpdateResult says what UpdateRefCAS did.
type RefUpdateResult struct {
	Created, Deleted bool
	Type             string // the object type of the new SHA: commit or tag
}

// UpdateRefCAS sets ref from oldSHA to newSHA ("" or the zero ID: absent, so oldSHA "" creates and newSHA "" deletes)
// only while ref is at oldSHA. The change is a push of doer from the repository to itself, so the pre-receive hook
// applies branch and tag protection, force-push rules, push rules and branch naming as for any push, receive-pack
// compares the old value under the ref lock (--force-with-lease), and post-receive runs as after a push. actionTaskID
// is the Actions task of a job token (0 otherwise): the hook then decides from the task's token permissions.
func UpdateRefCAS(ctx context.Context, doer *user_model.User, actionTaskID int64, repo *repo_model.Repository, gitRepo *git.Repository, ref, oldSHA, newSHA string) (*RefUpdateResult, error) {
	refName := git.RefName(ref)
	var short string
	switch {
	case refName.IsBranch():
		short = refName.BranchName()
	case refName.IsTag():
		short = refName.TagName()
	default:
		return nil, ErrRefNotAllowed
	}
	if short == "" || !git.IsValidRefPattern(ref) || refName.IsBranch() && pull_model.IsMergeQueueBranch(short) {
		return nil, ErrRefNotAllowed
	}

	ctx, gitRepo, unlock, err := repo_module.LockWriteGitRepo(ctx, repo, gitRepo)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := repo.MustNotBeArchived(); err != nil {
		return nil, err
	}

	objectFormat, err := gitRepo.GetObjectFormat()
	if err != nil {
		return nil, err
	}
	normalize := func(name, sha string) (string, error) {
		sha = strings.ToLower(sha)
		if sha == "" || sha == objectFormat.EmptyObjectID().String() {
			return "", nil
		}
		if len(sha) != objectFormat.FullLength() || !objectFormat.IsValid(sha) {
			return "", ErrRefInvalidSHA{Reason: name + " is not a full " + objectFormat.Name() + " object ID"}
		}
		return sha, nil
	}
	if oldSHA, err = normalize("old_sha", oldSHA); err != nil {
		return nil, err
	}
	if newSHA, err = normalize("new_sha", newSHA); err != nil {
		return nil, err
	}
	if oldSHA == newSHA {
		return nil, ErrRefInvalidSHA{Reason: "old_sha and new_sha are the same"}
	}
	var newType string
	if newSHA != "" {
		id, err := git.NewIDFromString(newSHA)
		if err != nil {
			return nil, err
		}
		typ, err := gitRepo.GetTagType(id)
		if git.IsErrNotExist(err) {
			return nil, ErrRefInvalidSHA{Reason: "new_sha does not exist in the repository"}
		} else if err != nil {
			return nil, err
		}
		if typ != "commit" && (refName.IsBranch() || typ != "tag") {
			return nil, ErrRefInvalidSHA{Reason: "new_sha is a " + typ + ", not a commit"}
		}
		newType = typ
	}

	current, err := refValue(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	if current != oldSHA {
		return nil, ErrRefMoved{Current: current}
	}
	if oldSHA == "" && refName.IsBranch() {
		// what CreateNewBranchFromCommit checks before its push: names that clash with other refs, branch naming
		if err := checkBranchName(ctx, repo, short); err != nil {
			return nil, err
		}
		if _, err := branchworkflow.CheckNewBranch(ctx, repo, doer.ID, false, short); err != nil {
			return nil, err
		}
	}

	env := repo_module.PushingEnvironment(ctx, doer, repo)
	if actionTaskID != 0 {
		env = append(env, private.EnvActionTaskID+"="+strconv.FormatInt(actionTaskID, 10))
	}
	// The lease makes receive-pack compare the old value under the ref lock (an empty value: the ref must not exist).
	// --porcelain tells "up to date" apart: someone else made the same change first, which this call didn't win.
	// explicit buffers: RunStdString drops stdout, where the porcelain status is, on a non-zero exit
	var outBuf, errBuf strings.Builder
	err = git.NewCommand(ctx, "push", "--porcelain").
		AddOptionFormat("--force-with-lease=%s", ref+":"+oldSHA).
		AddDashesAndList(repo.RepoPath(), newSHA+":"+ref).
		Run(&git.RunOpts{Env: env, Dir: repo.RepoPath(), Stdout: &outBuf, Stderr: &errBuf})
	stdout, stderr := outBuf.String(), errBuf.String()
	upToDate := err == nil && strings.Contains("\n"+stdout, "\n=\t")
	if err != nil || upToDate {
		current, err2 := refValue(ctx, repo, ref)
		if err2 != nil {
			return nil, err2
		}
		if current != oldSHA || upToDate {
			return nil, ErrRefMoved{Current: current}
		}
		if strings.Contains(stdout, "[remote rejected]") {
			rejected := &git.ErrPushRejected{StdOut: stdout, StdErr: stderr, Err: err}
			rejected.GenerateMessage()
			return nil, rejected
		}
		return nil, fmt.Errorf("push: %w - %s", err, stderr)
	}

	// After the push: in a transaction around it, the hooks' writes would wait for this one's lock (SQLite).
	res := &RefUpdateResult{Created: oldSHA == "", Deleted: newSHA == "", Type: newType}
	kind := "branch"
	if refName.IsTag() {
		kind = "tag"
	}
	ev := audit_model.Event{TargetType: kind, TargetName: short, Data: map[string]any{"name": short, "via": "ref_update"}}
	switch {
	case res.Created:
		ev.Data["commit"] = newSHA
		if kind == "branch" {
			ev.Action = "repo.branch.created"
		} else {
			ev.Action = "repo.tag.created"
		}
	case res.Deleted:
		ev.Data["commit"] = oldSHA
		if kind == "branch" {
			ev.Action = "repo.branch.deleted"
		} else {
			ev.Action = "repo.tag.deleted"
		}
	default:
		ev.Data["from"], ev.Data["commit"] = oldSHA, newSHA
		if kind == "branch" {
			ev.Action = "repo.branch.updated"
		} else {
			ev.Action = "repo.tag.updated"
		}
	}
	if err := repo_model.RecordRepoTarget(ctx, repo, ev); err != nil {
		return nil, fmt.Errorf("the ref was updated, but its audit entry failed: %w", err)
	}
	return res, nil
}

// refValue is the object ID ref points at itself (an annotated tag's tag object, not its commit), "" when it doesn't
// exist. for-each-ref, not rev-parse: rev-parse resolves a missing refs/heads/x to refs/tags/refs/heads/x and the like.
func refValue(ctx context.Context, repo *repo_model.Repository, ref string) (string, error) {
	stdout, _, err := git.NewCommand(ctx, "for-each-ref", "--format=%(objectname) %(refname)").AddDynamicArguments(ref).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		if sha, name, ok := strings.Cut(line, " "); ok && name == ref {
			return sha, nil
		}
	}
	return "", nil
}
