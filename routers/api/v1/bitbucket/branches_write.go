// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	"forgejo.org/modules/git"
	"forgejo.org/routers/api/v1/repo"
	"forgejo.org/services/branchworkflow"
	"forgejo.org/services/context"
	repo_service "forgejo.org/services/repository"
)

type branchRequest struct {
	Name       string `json:"name"`
	StartPoint string `json:"startPoint"`
	EndPoint   string `json:"endPoint"`
	DryRun     bool   `json:"dryRun"`
}

// branchName is the branch a request names, as a short name or refs/heads/<name>.
func branchName(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), git.BranchPrefix)
}

func readBranchRequest(ctx *context.APIContext) (*branchRequest, bool) {
	var req branchRequest
	if !readJSON(ctx, &req) {
		return nil, false
	}
	req.Name = branchName(req.Name)
	if req.Name == "" {
		ctx.Error(http.StatusBadRequest, "", "A branch name is required.")
		return nil, false
	}
	return &req, true
}

// writableGitRepo refuses branch changes in an empty repository or a mirror, as the native API does.
func writableGitRepo(ctx *context.APIContext) bool {
	switch {
	case ctx.Repo().Repository.IsEmpty:
		ctx.Error(http.StatusBadRequest, "", "The repository is empty.")
	case ctx.Repo().Repository.IsMirror:
		ctx.Error(http.StatusForbidden, "", "The repository is a mirror.")
	default:
		return true
	}
	return false
}

// CreateBranch creates a branch at startPoint (a commit ID or ref name, the default branch if empty) through the
// native branch service, so branch protection, the branching model and the pre-receive hook apply. The branch-utils
// endpoint answers 201, the core API 200.
func CreateBranch(status int) func(ctx *context.APIContext) {
	return func(ctx *context.APIContext) {
		if !writableGitRepo(ctx) {
			return
		}
		req, ok := readBranchRequest(ctx)
		if !ok {
			return
		}
		// the native API's binding rules (GitRefName, MaxSize(100))
		if !git.IsValidRefPattern(req.Name) || len(req.Name) > 100 {
			ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a valid branch name.", req.Name))
			return
		}
		r := ctx.Repo().Repository
		start := req.StartPoint
		if start == "" {
			start = r.DefaultBranch
		}
		commit, ok := getCommit(ctx, start)
		if !ok {
			return
		}
		err := repo_service.CreateNewBranchFromCommit(ctx, ctx.Doer(), r, ctx.Repo().GitRepo, commit.ID.String(), req.Name)
		if err != nil {
			switch {
			case models.IsErrTagAlreadyExists(err), git_model.IsErrBranchAlreadyExists(err), git.IsErrPushOutOfDate(err),
				git_model.IsErrBranchNameConflict(err):
				ctx.Error(http.StatusConflict, "", fmt.Sprintf("Branch '%s' already exists or overlaps with an existing ref.", req.Name))
			case git_model.IsErrBranchNameReserved(err):
				ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a valid branch name.", req.Name))
			default:
				if refused, ok := errors.AsType[branchworkflow.ErrBranchTypeRequired](err); ok {
					ctx.Error(http.StatusBadRequest, "", refused.Text(ctx.Locale))
				} else if message := repo.ProtectedBranchRefusal(err); message != "" {
					ctx.Error(http.StatusForbidden, "", message)
				} else {
					serverError(ctx, "CreateNewBranchFromCommit", err)
				}
			}
			return
		}
		ctx.JSON(status, toBranch(req.Name, commit.ID.String(), r.DefaultBranch))
	}
}

// DeleteBranch deletes a branch through the native branch service, so the default branch, protection rules (the
// default branch protection included) and the merge queue's branches are refused; endPoint is the commit the branch
// must still be at, and dryRun runs the same checks without deleting.
func DeleteBranch(ctx *context.APIContext) {
	if !writableGitRepo(ctx) {
		return
	}
	req, ok := readBranchRequest(ctx)
	if !ok {
		return
	}
	expected := req.EndPoint
	if expected != "" {
		commit, ok := getCommit(ctx, expected)
		if !ok {
			return
		}
		expected = commit.ID.String()
	}
	r := ctx.Repo().Repository
	var err error
	if req.DryRun {
		_, _, err = repo_service.CheckDeleteBranch(ctx, ctx.Doer(), r, ctx.Repo().GitRepo, req.Name, expected)
	} else {
		err = repo_service.DeleteBranch(ctx, ctx.Doer(), r, ctx.Repo().GitRepo, req.Name, expected)
	}
	switch {
	case err == nil:
		ctx.Status(http.StatusNoContent)
	case git.IsErrBranchNotExist(err):
		writeNotFound(ctx, exNoSuchBranch, fmt.Sprintf("Branch '%s' does not exist in repository '%s'.", req.Name, r.LowerName))
	case errors.Is(err, repo_service.ErrBranchIsDefault):
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Branch '%s' is the default branch and can't be deleted.", req.Name))
	case errors.Is(err, git_model.ErrBranchIsProtected):
		ctx.Error(http.StatusForbidden, "", fmt.Sprintf("Branch '%s' is protected and can't be deleted by you.", req.Name))
	case errors.Is(err, repo_service.ErrBranchHasNewCommits):
		ctx.Error(http.StatusConflict, "", fmt.Sprintf("Branch '%s' is not at the expected commit.", req.Name))
	default:
		serverError(ctx, "DeleteBranch", err)
	}
}
