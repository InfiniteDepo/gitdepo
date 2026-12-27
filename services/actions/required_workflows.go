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
	RequiredReasonSourceUnprotected = "source_unprotected" // a branch or tag pin that is no longer protected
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

// branchProtectsFiles reports whether the branch protection rules (repository, project or organization) of branch keep
// the files at paths from changing without review: one rule must restrict pushes without leaving any of the files to
// its unprotected file patterns, and a rule must restrict merges: a merge allow-list, or required approvals while the
// rules dismiss stale approvals (otherwise an approval still counts for what is pushed after it). A branch pin trusts
// exactly those who may still change the files.
func branchProtectsFiles(ctx context.Context, repoID int64, branch string, paths ...string) (bool, error) {
	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, repoID, branch)
	if err != nil {
		return false, err
	}
	dismissesStale, _ := git_model.StrictestDismissMode(rules)
	pushes, merges := false, false
	for _, rule := range rules {
		if (!rule.CanPush || rule.EnableWhitelist) && !slices.ContainsFunc(paths, func(p string) bool { return rule.IsUnprotectedFile(nil, p) }) {
			pushes = true
		}
		if rule.EnableMergeWhitelist || (rule.RequiredApprovals > 0 && dismissesStale) {
			merges = true
		}
	}
	return pushes && merges, nil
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
// ref names, for the file at path; a branch must still protect the file and a tag must still be protected.
func resolveRequiredWorkflowCommit(ctx context.Context, srcID int64, gitRepo *git.Repository, ref, path string) (*git.Commit, error) {
	var commit *git.Commit
	var err error
	switch {
	case actions_model.IsFullCommitID(ref):
		commit, err = gitRepo.GetCommit(ref)
	case strings.HasPrefix(ref, git.BranchPrefix):
		branch := strings.TrimPrefix(ref, git.BranchPrefix)
		if ok, err := branchProtectsFiles(ctx, srcID, branch, path); err != nil {
			return nil, err
		} else if !ok {
			return nil, sourceErr(RequiredReasonSourceUnprotected, fmt.Errorf("no protection rule restricts pushes and merges to %q for %s", branch, path))
		}
		commit, err = gitRepo.GetBranchCommit(branch)
	case strings.HasPrefix(ref, git.TagPrefix):
		tag := strings.TrimPrefix(ref, git.TagPrefix)
		if ok, err := git_model.IsTagProtected(ctx, srcID, tag); err != nil {
			return nil, err
		} else if !ok {
			return nil, sourceErr(RequiredReasonSourceUnprotected, fmt.Errorf("no tag protection rule covers %q", tag))
		}
		commit, err = gitRepo.GetTagCommit(tag)
	default:
		err = fmt.Errorf("unqualified ref %q", ref)
	}
	if err != nil {
		return nil, sourceErr(RequiredReasonSourceMissing, err)
	}
	return commit, nil
}

// RequiredWorkflowSource returns the source repository of rw, which must still belong to rw's owner (a repository
// transferred out of the organization is no source: its new owner could change the file). A pull mirror is a source
// for a commit pin only: its branches and tags follow the remote, and a sync doesn't go through the protection rules.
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
	if repo.IsMirror && !actions_model.IsFullCommitID(rw.Ref) {
		return nil, sourceErr(RequiredReasonSourceUnprotected, errors.New("the source repository is a mirror, which takes a full commit ID only, no branch or tag"))
	}
	return repo, nil
}

// ResolveRequiredWorkflow returns the commit of the source repository that the file of rw is read at now and the
// file's content, after every check of the source, the pin and the file. repos caches the opened source repositories
// by ID; the caller closes them.
func ResolveRequiredWorkflow(ctx context.Context, rw *actions_model.RequiredWorkflow, repos map[int64]*git.Repository) (*git.Commit, []byte, error) {
	src, err := RequiredWorkflowSource(ctx, rw)
	if err != nil {
		return nil, nil, err
	}
	gitRepo, ok := repos[rw.RepoID]
	if !ok {
		if gitRepo, err = gitrepo.OpenRepository(ctx, src); err != nil {
			return nil, nil, sourceErr(RequiredReasonSourceMissing, err)
		}
		repos[rw.RepoID] = gitRepo
	}
	commit, err := resolveRequiredWorkflowCommit(ctx, rw.RepoID, gitRepo, rw.Ref, rw.Path)
	if err != nil {
		return nil, nil, err
	}
	content, err := readRequiredWorkflow(ctx, commit, rw)
	return commit, content, err
}

// checkRequiredWorkflowContent refuses a required workflow file that doesn't parse or doesn't run on pull_request, and
// anything in it, or in a local workflow it calls (read with read from the same commit of the source, each once, at
// most maxUnexpandedCallFiles), that would come from the pull request's own checkout instead: a step that uses a local
// action (./…), and a call of a local workflow from a job with runs-on, which the server doesn't expand. It returns
// the paths of the called local workflows it read.
func checkRequiredWorkflowContent(content []byte, read func(path string) ([]byte, error)) ([]string, error) {
	invalid := func(format string, args ...any) ([]string, error) {
		return nil, sourceErr(RequiredReasonSourceMissing, util.NewInvalidArgumentErrorf(format, args...))
	}
	if _, err := jobparser.Parse(content, false); err != nil {
		return invalid("the workflow file is invalid: %v", err)
	}
	wf, err := model.ReadWorkflow(bytes.NewReader(content), false)
	if err != nil {
		return invalid("the workflow file is invalid: %v", err)
	}
	if !slices.Contains(wf.On(), actions_module.GithubEventPullRequest) {
		return invalid("the workflow must run on pull_request")
	}
	files, seen := []*model.Workflow{wf}, map[string]bool{}
	for len(files) > 0 {
		wf, files = files[0], files[1:]
		for name, job := range wf.Jobs {
			if job == nil {
				continue
			}
			for _, step := range job.Steps {
				if step != nil && (strings.HasPrefix(step.Uses, "./") || strings.HasPrefix(step.Uses, ".\\")) {
					return invalid("job %q uses a local action (%s), which would come from the pull request", name, step.Uses)
				}
			}
			if strings.HasPrefix(job.Uses, ".\\") {
				return invalid("job %q calls a local workflow by a path with a backslash (%s): write ./…", name, job.Uses)
			}
			if !strings.HasPrefix(job.Uses, "./") {
				continue
			}
			if !job.RawRunsOn.IsZero() {
				return invalid("job %q calls a local workflow (%s) and has runs-on, so the file would come from the pull request: remove runs-on", name, job.Uses)
			}
			if seen[job.Uses] {
				continue
			}
			if len(seen) >= maxUnexpandedCallFiles {
				return invalid("the workflow calls more than %d local workflows", maxUnexpandedCallFiles)
			}
			seen[job.Uses] = true
			called, err := read(job.Uses)
			if err != nil {
				return invalid("the called workflow %s can't be read", job.Uses)
			}
			calledWorkflow, err := model.ReadWorkflow(bytes.NewReader(called), false)
			if err != nil {
				return invalid("the called workflow %s is invalid: %v", job.Uses, err)
			}
			files = append(files, calledWorkflow)
		}
	}
	called := make([]string, 0, len(seen))
	for uses := range seen {
		called = append(called, path.Clean(uses))
	}
	return called, nil
}

// readRequiredWorkflow reads and checks the file of rw at commit. The local workflows it calls run too, so a branch
// pin must protect them together with the file.
func readRequiredWorkflow(ctx context.Context, commit *git.Commit, rw *actions_model.RequiredWorkflow) ([]byte, error) {
	content, err := readLocalWorkflow(commit, rw.Path)
	if err != nil {
		return nil, sourceErr(RequiredReasonSourceMissing, err)
	}
	called, err := checkRequiredWorkflowContent(content, func(path string) ([]byte, error) { return readLocalWorkflow(commit, path) })
	if err != nil {
		return nil, err
	}
	if branch, ok := strings.CutPrefix(rw.Ref, git.BranchPrefix); ok && len(called) > 0 {
		if ok, err := branchProtectsFiles(ctx, rw.RepoID, branch, append(called, rw.Path)...); err != nil {
			return nil, err
		} else if !ok {
			return nil, sourceErr(RequiredReasonSourceUnprotected, fmt.Errorf("no protection rule restricts pushes to %q for %s and every workflow it calls", branch, rw.Path))
		}
	}
	return content, nil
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
		commit, content, err := ResolveRequiredWorkflow(ctx, rw, repos)
		if err != nil {
			log.Warn("required workflow %d: %s of source repository %d at %q: %v", rw.ID, rw.Path, rw.RepoID, rw.Ref, err)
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
	if len(opts.BranchPatterns) > actions_model.MaxRequiredWorkflowBranchPatterns || len(opts.TargetRepos) > actions_model.MaxRequiredWorkflowTargetRepos {
		return nil, util.NewInvalidArgumentErrorf("at most %d branch patterns and %d selected repositories", actions_model.MaxRequiredWorkflowBranchPatterns, actions_model.MaxRequiredWorkflowTargetRepos)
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
	unprotected := util.NewInvalidArgumentErrorf("a branch pin needs branch protection that restricts pushes (not leaving the workflow file or a workflow it calls unprotected) and merges (a merge allow-list, or required approvals with stale approvals dismissed); a tag pin needs a tag protection rule")
	commit, err := resolveRequiredWorkflowCommit(ctx, src.ID, gitRepo, rw.Ref, rw.Path)
	if err != nil {
		if RequiredWorkflowReason(err) == RequiredReasonSourceUnprotected {
			return nil, unprotected
		}
		return nil, util.NewInvalidArgumentErrorf("%q names no branch, tag or commit", rw.Ref)
	}
	if _, err := readRequiredWorkflow(ctx, commit, rw); err != nil {
		if RequiredWorkflowReason(err) == RequiredReasonSourceUnprotected {
			return nil, unprotected
		}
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
