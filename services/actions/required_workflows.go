// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	actions_model "forgejo.org/models/actions"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	webhook_module "forgejo.org/modules/webhook"

	"code.forgejo.org/forgejo/runner/v13/act/jobparser"
	"code.forgejo.org/forgejo/runner/v13/act/model"
)

// isRequiredWorkflowEvent reports whether input is a pull request event that runs the required workflows: opened,
// reopened or synchronized (the default activity types of pull_request), and edited to another base branch, which
// can bring other required workflows.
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
	case api.HookIssueEdited:
		return payload.Changes != nil && payload.Changes.Ref != nil
	}
	return false
}

// Reasons a required workflow can't run, shown in the merge box.
const (
	RequiredReasonSourceMissing     = "source_missing"     // the source repository, ref or file is gone or invalid
	RequiredReasonSourceUnprotected = "source_unprotected" // a branch pin whose branch no longer restricts pushes
	RequiredReasonActionsDisabled   = "actions_disabled"   // Actions is off or hidden in the target repository
)

// RequiredWorkflowSourceError is why the file of a required workflow can't be read: Reason is one of the
// RequiredReason* values.
type RequiredWorkflowSourceError struct {
	Reason string
	Err    error
}

func (e *RequiredWorkflowSourceError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *RequiredWorkflowSourceError) Unwrap() error { return e.Err }

func sourceErr(reason string, err error) error {
	return &RequiredWorkflowSourceError{Reason: reason, Err: err}
}

// RequiredWorkflowReason returns the RequiredReason* of err, RequiredReasonSourceMissing for any other error.
func RequiredWorkflowReason(err error) string {
	if se, ok := errors.AsType[*RequiredWorkflowSourceError](err); ok {
		return se.Reason
	}
	return RequiredReasonSourceMissing
}

// branchRestrictsPushes reports whether a branch protection rule (repository, project or organization) of branch
// restricts who may push it: a branch pin trusts exactly those who may.
func branchRestrictsPushes(ctx context.Context, repoID int64, branch string) (bool, error) {
	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, repoID, branch)
	if err != nil {
		return false, err
	}
	for _, rule := range rules {
		if !rule.CanPush || rule.EnableWhitelist {
			return true, nil
		}
	}
	return false, nil
}

// qualifyRequiredWorkflowRef returns ref of gitRepo fully qualified (refs/heads/…, refs/tags/… or a full commit ID).
// A short name that is both a branch and a tag is refused: which one it meant would depend on the order of checks.
func qualifyRequiredWorkflowRef(gitRepo *git.Repository, ref string) (string, error) {
	if actions_model.IsFullCommitID(ref) || strings.HasPrefix(ref, git.BranchPrefix) || strings.HasPrefix(ref, git.TagPrefix) {
		return ref, nil
	}
	isBranch, isTag := gitRepo.IsBranchExist(ref), gitRepo.IsTagExist(ref)
	switch {
	case isBranch && isTag:
		return "", util.NewInvalidArgumentErrorf("%q is both a branch and a tag: write refs/heads/%s or refs/tags/%s", ref, ref, ref)
	case isBranch:
		return git.BranchPrefix + ref, nil
	case isTag:
		return git.TagPrefix + ref, nil
	}
	return "", util.NewInvalidArgumentErrorf("no branch, tag or commit %q", ref)
}

// resolveRequiredWorkflowCommit returns the commit of the source repository srcID (opened as gitRepo) that the qualified
// ref of rw names; a branch must still restrict pushes.
func resolveRequiredWorkflowCommit(ctx context.Context, srcID int64, gitRepo *git.Repository, ref string) (*git.Commit, error) {
	var commit *git.Commit
	var err error
	switch {
	case actions_model.IsFullCommitID(ref):
		commit, err = gitRepo.GetCommit(ref)
	case strings.HasPrefix(ref, git.BranchPrefix):
		branch := strings.TrimPrefix(ref, git.BranchPrefix)
		if ok, err := branchRestrictsPushes(ctx, srcID, branch); err != nil {
			return nil, err
		} else if !ok {
			return nil, sourceErr(RequiredReasonSourceUnprotected, fmt.Errorf("no protection rule restricts pushes to %q", branch))
		}
		commit, err = gitRepo.GetBranchCommit(branch)
	case strings.HasPrefix(ref, git.TagPrefix):
		commit, err = gitRepo.GetTagCommit(strings.TrimPrefix(ref, git.TagPrefix))
	default:
		err = fmt.Errorf("unqualified ref %q", ref)
	}
	if err != nil {
		return nil, sourceErr(RequiredReasonSourceMissing, err)
	}
	return commit, nil
}

// RequiredWorkflowSource returns the source repository of rw, which must still belong to rw's owner (a repository
// transferred out of the organization is no source: its new owner could change the file).
func RequiredWorkflowSource(ctx context.Context, rw *actions_model.RequiredWorkflow) (*repo_model.Repository, error) {
	repo, err := repo_model.GetRepositoryByID(ctx, rw.RepoID)
	if err != nil {
		return nil, sourceErr(RequiredReasonSourceMissing, err)
	}
	if repo.OwnerID != rw.OwnerID {
		return nil, sourceErr(RequiredReasonSourceMissing, errors.New("the source repository is no longer in the organization"))
	}
	if repo.IsEmpty || repo.IsBeingCreated() {
		return nil, sourceErr(RequiredReasonSourceMissing, errors.New("the source repository is empty"))
	}
	return repo, nil
}

// ResolveRequiredWorkflow returns the commit of the source repository that the file of rw is read at now. repos
// caches the opened source repositories by ID; the caller closes them.
func ResolveRequiredWorkflow(ctx context.Context, rw *actions_model.RequiredWorkflow, repos map[int64]*git.Repository) (*git.Commit, *git.Repository, error) {
	gitRepo, ok := repos[rw.RepoID]
	if !ok {
		src, err := RequiredWorkflowSource(ctx, rw)
		if err != nil {
			return nil, nil, err
		}
		if gitRepo, err = gitrepo.OpenRepository(ctx, src); err != nil {
			return nil, nil, sourceErr(RequiredReasonSourceMissing, err)
		}
		repos[rw.RepoID] = gitRepo
	}
	commit, err := resolveRequiredWorkflowCommit(ctx, rw.RepoID, gitRepo, rw.Ref)
	return commit, gitRepo, err
}

// checkRequiredWorkflowContent refuses a required workflow file that doesn't parse, doesn't run on pull_request or
// uses a local action (./…): that would run an action of the pull request's own checkout.
func checkRequiredWorkflowContent(content []byte) error {
	if _, err := jobparser.Parse(content, false); err != nil {
		return sourceErr(RequiredReasonSourceMissing, util.NewInvalidArgumentErrorf("the workflow file is invalid: %v", err))
	}
	wf, err := model.ReadWorkflow(bytes.NewReader(content), false)
	if err != nil {
		return sourceErr(RequiredReasonSourceMissing, util.NewInvalidArgumentErrorf("the workflow file is invalid: %v", err))
	}
	if !slices.Contains(wf.On(), actions_module.GithubEventPullRequest) {
		return sourceErr(RequiredReasonSourceMissing, util.NewInvalidArgumentErrorf("the workflow must run on pull_request"))
	}
	for name, job := range wf.Jobs {
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "./") || strings.HasPrefix(step.Uses, ".\\") {
				return sourceErr(RequiredReasonSourceMissing, util.NewInvalidArgumentErrorf("job %q uses a local action (%s), which would come from the pull request", name, step.Uses))
			}
		}
	}
	return nil
}

// readRequiredWorkflow reads and checks the file of rw at commit.
func readRequiredWorkflow(commit *git.Commit, rw *actions_model.RequiredWorkflow) ([]byte, error) {
	content, err := readLocalWorkflow(commit, rw.Path)
	if err != nil {
		return nil, sourceErr(RequiredReasonSourceMissing, err)
	}
	return content, checkRequiredWorkflowContent(content)
}

// detectRequiredWorkflows returns the required workflows that apply to the pull request event of input. Their files
// are read on the server from the source repositories, whose readers the target repository's users need not be:
// only the content (and the source's local reusable workflows) goes into the run. closer closes the source
// repositories once the runs are inserted.
func detectRequiredWorkflows(ctx context.Context, input *NotifyInput) (detected []*actions_module.DetectedWorkflow, closer func(), err error) {
	closer = func() {}
	if !isRequiredWorkflowEvent(input) {
		return nil, closer, nil
	}
	rws, err := actions_model.MatchRequiredWorkflows(ctx, input.Repo, input.PullRequest.BaseBranch)
	if err != nil || len(rws) == 0 {
		return nil, closer, err
	}
	// fork pull requests get the same approval as the repository's own pull_request workflows; the run is always of
	// the head commit, as theirs are (only their files may come from the base)
	_, approval, err := getPullRequestCommitAndApproval(ctx, input.PullRequest, input.Doer, input.Event)
	if err != nil {
		return nil, closer, fmt.Errorf("getPullRequestCommitAndApproval: %w", err)
	}

	repos := map[int64]*git.Repository{}
	closer = func() {
		for _, r := range repos {
			r.Close()
		}
	}
	for _, rw := range rws {
		// a workflow that can't be read stays without a run, so the pull request can't merge; the merge box says why
		commit, _, err := ResolveRequiredWorkflow(ctx, rw, repos)
		if err != nil {
			log.Warn("required workflow %d: source repository %d at %q: %v", rw.ID, rw.RepoID, rw.Ref, err)
			continue
		}
		content, err := readRequiredWorkflow(commit, rw)
		if err != nil {
			log.Warn("required workflow %d: reading %s at %q: %v", rw.ID, rw.Path, rw.Ref, err)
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
	src, err := repo_model.GetRepositoryByName(ctx, ownerID, strings.TrimSpace(opts.Repo))
	if err != nil {
		if repo_model.IsErrRepoNotExist(err) {
			return nil, util.NewInvalidArgumentErrorf("the source repository does not exist")
		}
		return nil, err
	}
	rw.RepoID = src.ID
	if src, err = RequiredWorkflowSource(ctx, rw); err != nil {
		return nil, util.NewInvalidArgumentErrorf("%v", errors.Unwrap(err))
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, src)
	if err != nil {
		return nil, err
	}
	defer gitRepo.Close()
	if rw.Ref, err = qualifyRequiredWorkflowRef(gitRepo, rw.Ref); err != nil {
		return nil, err
	}
	if err := rw.Validate(); err != nil {
		return nil, err
	}
	commit, err := resolveRequiredWorkflowCommit(ctx, src.ID, gitRepo, rw.Ref)
	if err != nil {
		if RequiredWorkflowReason(err) == RequiredReasonSourceUnprotected {
			return nil, util.NewInvalidArgumentErrorf("a branch pin needs a protection rule of that branch that restricts pushes")
		}
		return nil, util.NewInvalidArgumentErrorf("%q names no branch, tag or commit", rw.Ref)
	}
	if _, err := readRequiredWorkflow(commit, rw); err != nil {
		if errors.Is(err, util.ErrInvalidArgument) {
			return nil, errors.Unwrap(err)
		}
		return nil, util.NewInvalidArgumentErrorf("the workflow file can't be read at %q", rw.Ref)
	}
	return rw, actions_model.InsertRequiredWorkflow(ctx, rw)
}

// requiredJobWorkflowRef returns job_workflow_ref (source/path@ref) and job_workflow_sha (the commit the file was read
// at) of a required run, so an OIDC token tells a required run from the target repository's own workflows.
func requiredJobWorkflowRef(ctx context.Context, run *actions_model.ActionRun) (string, string, error) {
	src, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, run.RequiredWorkflowRepoID) // a name only
	if err != nil {
		return "", "", err
	}
	sha := run.GetWorkflowSourceCommit()
	ref := sha
	if rw, err := actions_model.GetRequiredWorkflowByID(ctx, run.RequiredWorkflowID); err == nil {
		ref = rw.Ref
	} else if !errors.Is(err, util.ErrNotExist) {
		return "", "", err
	}
	return fmt.Sprintf("%s/%s/%s@%s", src.FullName(), run.WorkflowDirectory, run.WorkflowID, ref), sha, nil
}
