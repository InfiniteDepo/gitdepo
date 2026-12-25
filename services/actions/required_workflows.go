// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	actions_model "forgejo.org/models/actions"
	repo_model "forgejo.org/models/repo"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	webhook_module "forgejo.org/modules/webhook"

	"code.forgejo.org/forgejo/runner/v13/act/jobparser"
)

// isRequiredWorkflowEvent reports whether input is a pull request event that runs the required workflows: opened,
// reopened or synchronized, the default activity types of pull_request.
func isRequiredWorkflowEvent(input *NotifyInput) bool {
	if input.PullRequest == nil || (input.Event != webhook_module.HookEventPullRequest && input.Event != webhook_module.HookEventPullRequestSync) {
		return false
	}
	payload, ok := input.Payload.(*api.PullRequestPayload)
	if !ok {
		return false
	}
	switch payload.Action {
	case api.HookIssueOpened, api.HookIssueReOpened, api.HookIssueSynchronized:
		return true
	}
	return false
}

// ResolveRequiredWorkflowCommit returns the commit of gitRepo that ref names: a full commit ID, else a branch, else a
// tag.
func ResolveRequiredWorkflowCommit(gitRepo *git.Repository, ref string) (*git.Commit, error) {
	if actions_model.IsFullCommitID(ref) {
		return gitRepo.GetCommit(ref)
	}
	if gitRepo.IsBranchExist(ref) {
		return gitRepo.GetBranchCommit(ref)
	}
	if gitRepo.IsTagExist(ref) {
		return gitRepo.GetTagCommit(ref)
	}
	return nil, util.NewNotExistErrorf("no branch, tag or commit %q", ref)
}

// RequiredWorkflowSource returns the source repository of rw, which must still belong to rw's owner (a repository
// transferred out of the organization is no source: its new owner could change the file).
func RequiredWorkflowSource(ctx context.Context, rw *actions_model.RequiredWorkflow) (*repo_model.Repository, error) {
	repo, err := repo_model.GetRepositoryByID(ctx, rw.RepoID)
	if err != nil {
		return nil, err
	}
	if rw.OwnerID != 0 && repo.OwnerID != rw.OwnerID {
		return nil, util.NewNotExistErrorf("the source repository is no longer in the organization")
	}
	if repo.IsEmpty || repo.IsBeingCreated() {
		return nil, util.NewNotExistErrorf("the source repository is empty")
	}
	return repo, nil
}

// ReadRequiredWorkflow reads the file of rw at its ref from the source repository opened as gitRepo, and returns it
// with the commit it was read at.
func ReadRequiredWorkflow(gitRepo *git.Repository, rw *actions_model.RequiredWorkflow) ([]byte, *git.Commit, error) {
	commit, err := ResolveRequiredWorkflowCommit(gitRepo, rw.Ref)
	if err != nil {
		return nil, nil, err
	}
	content, err := readLocalWorkflow(commit, rw.Path)
	if err != nil {
		return nil, nil, err
	}
	return content, commit, nil
}

// detectRequiredWorkflows returns the required workflows that apply to the pull request event of input. Their files
// are read on the server from the source repositories, whose readers the target repository's users need not be:
// only the content (and the source's local reusable workflows) goes into the run. closer closes the source
// repositories once the runs are inserted.
func detectRequiredWorkflows(ctx context.Context, input *NotifyInput) (detected []*actions_module.DetectedWorkflow, closer func(), err error) {
	var opened []*git.Repository
	closer = func() {
		for _, r := range opened {
			r.Close()
		}
	}
	if !isRequiredWorkflowEvent(input) {
		return nil, closer, nil
	}
	rws, err := actions_model.MatchRequiredWorkflows(ctx, input.Repo, input.PullRequest.BaseBranch)
	if err != nil || len(rws) == 0 {
		return nil, closer, err
	}
	// fork pull requests get the same approval as the repository's own pull_request workflows
	_, approval, err := getPullRequestCommitAndApproval(ctx, input.PullRequest, input.Doer, input.Event)
	if err != nil {
		return nil, closer, fmt.Errorf("getPullRequestCommitAndApproval: %w", err)
	}

	repos := map[int64]*git.Repository{}
	for _, rw := range rws {
		gitRepo, ok := repos[rw.RepoID]
		if !ok {
			src, err := RequiredWorkflowSource(ctx, rw)
			if err == nil {
				gitRepo, err = gitrepo.OpenRepository(ctx, src)
			}
			if err != nil {
				// the check stays missing, so the pull request can't merge
				log.Error("required workflow %d: source repository %d: %v", rw.ID, rw.RepoID, err)
				continue
			}
			opened = append(opened, gitRepo)
			repos[rw.RepoID] = gitRepo
		}
		content, commit, err := ReadRequiredWorkflow(gitRepo, rw)
		if err != nil {
			log.Error("required workflow %d: reading %s at %q: %v", rw.ID, rw.Path, rw.Ref, err)
			continue
		}
		detected = append(detected, &actions_module.DetectedWorkflow{
			EntryName:              path.Base(rw.Path),
			EntryDirectory:         path.Dir(rw.Path),
			TriggerEvent:           &jobparser.Event{Name: actions_module.GithubEventPullRequest},
			Content:                content,
			NeedApproval:           approval,
			SourceCommit:           commit,
			RequiredWorkflowID:     rw.ID,
			RequiredWorkflowRepoID: rw.RepoID,
		})
	}
	return detected, closer, nil
}

// CreateRequiredWorkflowOptions describes a required workflow of an organization; repositories are named within it.
type CreateRequiredWorkflowOptions struct {
	Name           string
	Repo           string // the source repository
	Path           string
	Ref            string
	Target         actions_model.RequiredWorkflowTarget
	TargetRepos    []string
	TargetPattern  string
	BranchPatterns []string
}

// CreateRequiredWorkflow creates a required workflow of the organization ownerID, after checking that its source and
// selected repositories are root repositories of the organization and that the file reads and parses at the ref.
func CreateRequiredWorkflow(ctx context.Context, doerID, ownerID int64, opts CreateRequiredWorkflowOptions) (*actions_model.RequiredWorkflow, error) {
	rw := &actions_model.RequiredWorkflow{
		OwnerID: ownerID, Name: strings.TrimSpace(opts.Name), Path: strings.TrimSpace(opts.Path), Ref: strings.TrimSpace(opts.Ref),
		TargetType: opts.Target, TargetPattern: strings.TrimSpace(opts.TargetPattern), CreatorID: doerID,
	}
	for _, p := range opts.BranchPatterns {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(rw.BranchPatterns, p) {
			rw.BranchPatterns = append(rw.BranchPatterns, p)
		}
	}
	if rw.TargetType != actions_model.RequiredWorkflowTargetPattern {
		rw.TargetPattern = ""
	}
	if rw.TargetType == actions_model.RequiredWorkflowTargetSelected {
		for _, name := range opts.TargetRepos {
			if name = strings.TrimSpace(name); name == "" {
				continue
			}
			repo, err := repo_model.GetRepositoryByName(ctx, ownerID, name)
			if err != nil {
				if repo_model.IsErrRepoNotExist(err) {
					return nil, util.NewInvalidArgumentErrorf("repository %q does not exist", name)
				}
				return nil, err
			}
			if !slices.Contains(rw.TargetRepoIDs, repo.ID) {
				rw.TargetRepoIDs = append(rw.TargetRepoIDs, repo.ID)
			}
		}
	}
	if err := rw.Validate(); err != nil {
		return nil, err
	}

	src, err := repo_model.GetRepositoryByName(ctx, ownerID, strings.TrimSpace(opts.Repo))
	if err != nil {
		if repo_model.IsErrRepoNotExist(err) {
			return nil, util.NewInvalidArgumentErrorf("the source repository does not exist")
		}
		return nil, err
	}
	rw.RepoID = src.ID
	if src, err = RequiredWorkflowSource(ctx, rw); err != nil {
		return nil, util.NewInvalidArgumentErrorf("%v", err)
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, src)
	if err != nil {
		return nil, err
	}
	defer gitRepo.Close()
	content, _, err := ReadRequiredWorkflow(gitRepo, rw)
	if err != nil {
		return nil, util.NewInvalidArgumentErrorf("the workflow file can't be read at %q", rw.Ref)
	}
	if _, err := jobparser.Parse(content, false); err != nil {
		return nil, util.NewInvalidArgumentErrorf("the workflow file is invalid: %v", err)
	}
	return rw, actions_model.InsertRequiredWorkflow(ctx, rw)
}
