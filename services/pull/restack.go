// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	repo_module "forgejo.org/modules/repository"
)

// ErrRestackRefused is returned when the doer may not rewrite the head branch of a pull request: it is not a branch of
// the base repository (a fork or an AGit pull request), or the doer may not push or force-push to it.
var ErrRestackRefused = errors.New("the head branch can't be restacked")

// ErrRestackConflict is returned when a commit of a pull request does not apply onto its new base. The head branch is
// left as it was.
type ErrRestackConflict struct {
	CommitSHA string
	Err       error
}

func (e ErrRestackConflict) Error() string {
	return fmt.Sprintf("restack conflict at commit %s: %v", e.CommitSHA, e.Err)
}

func (e ErrRestackConflict) Unwrap() error {
	return e.Err
}

// CanRestack reports whether doer may rewrite the head branch of pr: a branch of the base repository, which is not
// archived, where the doer may write code and which every matching branch rule lets the doer push and force-push to.
// The pre-receive hook checks the push again.
func CanRestack(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest) (bool, error) {
	if doer == nil || pr.Flow == issues_model.PullRequestFlowAGit || pr.HeadRepoID != pr.BaseRepoID {
		return false, nil
	}
	if err := pr.LoadHeadRepo(ctx); err != nil {
		return false, err
	}
	if pr.HeadRepo == nil || pr.HeadRepo.IsArchived {
		return false, nil
	}
	perm, err := access_model.GetUserRepoPermission(ctx, pr.HeadRepo, doer)
	if err != nil {
		return false, err
	}
	if !perm.CanWrite(unit.TypeCode) {
		return false, nil
	}
	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, pr.HeadRepoID, pr.HeadBranch)
	if err != nil {
		return false, err
	}
	for _, pb := range rules {
		pb.Repo = pr.HeadRepo
		if !pb.CanUserPush(ctx, doer) || !pb.CanUserForcePush(ctx, doer) {
			return false, nil
		}
	}
	return true, nil
}

// Restack rebases the commits of pr that are not in upstream (the head of the pull request it was stacked on) onto its
// base branch in a temporary clone, and force-pushes the result to its head branch as doer, through the same hooks
// and checks as any push. An empty upstream rebases every commit the base branch lacks. headCommitID is the head the
// caller saw: the push is refused if the branch moved since. It returns the new head, headCommitID if nothing moved.
// A conflict returns ErrRestackConflict and leaves the branch as it was.
func Restack(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, headCommitID, upstream string) (string, error) {
	if ok, err := CanRestack(ctx, doer, pr); err != nil {
		return "", err
	} else if !ok {
		return "", ErrRestackRefused
	}
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return "", err
	}

	// the head repository takes the push, as in Update (CanRestack loaded it)
	ctx, unlock, err := repo_module.LockWrite(ctx, pr.HeadRepo)
	if err != nil {
		return "", err
	}
	defer unlock()
	ctx, release, err := lockPull(ctx, pr.ID)
	if err != nil {
		return "", err
	}
	defer release()

	mergeCtx, cancel, err := createTemporaryRepoForMerge(ctx, pr, doer, headCommitID)
	if err != nil {
		return "", err
	}
	defer cancel()

	if err := rebaseTrackingOnToBase(mergeCtx, repo_model.MergeStyleRebaseUpdate, upstream); err != nil {
		if conflict, ok := errors.AsType[models.ErrRebaseConflicts](err); ok {
			return "", ErrRestackConflict{CommitSHA: conflict.CommitSHA, Err: err}
		}
		return "", err
	}
	newHead, _, err := git.NewCommand(ctx, "rev-parse").AddDynamicArguments(stagingBranch).RunStdString(&git.RunOpts{Dir: mergeCtx.tmpBasePath})
	if err != nil {
		return "", fmt.Errorf("rev-parse staging: %w", err)
	}
	if newHead = strings.TrimSpace(newHead); newHead == headCommitID {
		return headCommitID, nil
	}

	// a plain push of the doer (no pull request): the rules of the head branch apply in full
	mergeCtx.outbuf.Reset()
	mergeCtx.errbuf.Reset()
	if err := git.NewCommand(ctx, "push").AddOptionFormat("--force-with-lease=%s:%s", git.BranchPrefix+pr.HeadBranch, headCommitID).
		AddArguments("head_repo").AddDynamicArguments(stagingBranch + ":" + git.BranchPrefix + pr.HeadBranch).
		Run(&git.RunOpts{
			Env:    repo_module.FullPushingEnvironment(ctx, doer, doer, pr.HeadRepo, pr.HeadRepo.Name, 0),
			Dir:    mergeCtx.tmpBasePath,
			Stdout: mergeCtx.outbuf,
			Stderr: mergeCtx.errbuf,
		}); err != nil {
		switch errbuf := mergeCtx.errbuf.String(); {
		case strings.Contains(errbuf, "! [remote rejected]"):
			err := &git.ErrPushRejected{StdOut: mergeCtx.outbuf.String(), StdErr: errbuf, Err: err}
			err.GenerateMessage()
			return "", err
		case strings.Contains(errbuf, "stale info"), strings.Contains(errbuf, "non-fast-forward"), strings.Contains(errbuf, "! [rejected]"):
			return "", &git.ErrPushOutOfDate{StdOut: mergeCtx.outbuf.String(), StdErr: errbuf, Err: err}
		}
		return "", fmt.Errorf("git push: %s", mergeCtx.errbuf.String())
	}
	// the pull ref, the conflict check and the staleness of the reviews follow from the push, as for any push
	return newHead, nil
}

// FormerParentHead returns the head of the merged pull request that pr was stacked on until it was retargeted to its
// base branch, if pr still carries commits of it that the base branch lacks (it was squash-merged or rebased), else
// "". The former parent is read from the latest target branch change to the current base branch.
func FormerParentHead(ctx context.Context, gitRepo *git.Repository, pr *issues_model.PullRequest) (string, error) {
	head, err := mergedFormerParentHead(ctx, gitRepo, pr)
	if err != nil || head == "" {
		return "", err
	}
	prHead, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
	if err != nil {
		return "", err
	}
	if !isAncestor(ctx, gitRepo.Path, head, prHead) || isAncestor(ctx, gitRepo.Path, head, git.BranchPrefix+pr.BaseBranch) {
		return "", nil
	}
	return head, nil
}

// mergedFormerParentHead returns the head of the merged pull request that pr was stacked on until it was retargeted
// to its base branch, "" if there is none.
func mergedFormerParentHead(ctx context.Context, gitRepo *git.Repository, pr *issues_model.PullRequest) (string, error) {
	comments, err := issues_model.FindComments(ctx, &issues_model.FindCommentsOptions{IssueID: pr.IssueID, Type: issues_model.CommentTypeChangeTargetBranch})
	if err != nil {
		return "", err
	}
	oldBase := ""
	for _, c := range comments {
		if c.NewRef == pr.BaseBranch {
			oldBase = c.OldRef // the comments come oldest first
		}
	}
	if oldBase == "" {
		return "", nil
	}
	parent, err := issues_model.GetLatestMergedPullRequestByHeadBranch(ctx, pr.BaseRepoID, oldBase, pr.BaseBranch)
	if err != nil || parent == nil {
		return "", err
	}
	head, err := gitRepo.GetRefCommitID(parent.GetGitRefName())
	if err != nil {
		return "", nil // the ref is gone: nothing to tell its commits by
	}
	return head, nil
}

// isAncestor reports whether commit a is an ancestor of b in the repository at repoPath.
func isAncestor(ctx context.Context, repoPath, a, b string) bool {
	_, _, err := git.NewCommand(ctx, "merge-base", "--is-ancestor").AddDynamicArguments(a, b).RunStdString(&git.RunOpts{Dir: repoPath})
	return err == nil
}

// RestackStack restacks the pull requests of the stack from the bottom up to pr. expected lists them as the client saw
// them, from the bottom; the call is refused with ErrStackChanged unless it is the current chain. The bottom pull
// request is restacked onto its base branch only if it carries commits of a merged former parent (FormerParentHead);
// every other one onto the head of its parent, with only its own commits: those not in the old head of its parent,
// the one before this call rewrote it, else the latest one a force push of the parent replaced (previousParentHead),
// else every commit its parent lacks. Nothing is rewritten unless every pull
// request still has the head the client saw. It stops at the first failure with
// ErrStackMerge and returns the indexes of the pull requests whose head branch it rewrote, which stay rewritten.
func RestackStack(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, expected []StackHead) ([]int64, error) {
	chain, err := stackChain(ctx, pr, expected)
	if err != nil {
		return nil, err
	}
	if err := chain[0].LoadBaseRepo(ctx); err != nil {
		return nil, err
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, chain[0].BaseRepo)
	if err != nil {
		return nil, err
	}
	defer gitRepo.Close()

	for i, p := range chain {
		if sha, err := gitRepo.GetRefCommitID(p.GetGitRefName()); err != nil {
			return nil, err
		} else if sha != expected[i].HeadCommitID {
			return nil, ErrStackMerge{Index: p.Index, Err: models.ErrSHADoesNotMatch{GivenSHA: expected[i].HeadCommitID, CurrentSHA: sha}}
		}
	}

	var restacked []int64
	oldHead := "" // the head of the previous pull request before this call rewrote it, "" if it did not
	for i, p := range chain {
		head := expected[i].HeadCommitID
		upstream := oldHead
		switch {
		case i == 0:
			if upstream, err = FormerParentHead(ctx, gitRepo, p); err != nil {
				return restacked, err
			} else if upstream == "" {
				continue
			}
		case upstream == "" && isAncestor(ctx, gitRepo.Path, git.BranchPrefix+p.BaseBranch, head):
			continue // it has every commit of its parent
		case upstream == "":
			if upstream, err = previousParentHead(ctx, gitRepo, chain[i-1], head); err != nil {
				return restacked, err
			}
		}
		newHead, err := Restack(ctx, doer, p, head, upstream)
		if err != nil {
			return restacked, ErrStackMerge{Index: p.Index, Err: err}
		}
		oldHead = ""
		if newHead != head {
			restacked = append(restacked, p.Index)
			oldHead = head
		}
	}
	return restacked, nil
}

// maxParentForcePushes is the most force pushes of a parent previousParentHead looks at.
const maxParentForcePushes = 20

// previousParentHead returns the latest head that a force push of the pull request parent replaced, that head still
// contains and whose commits all have an equivalent in the parent's current head (so restacking onto it drops none of
// the child's own work, e.g. after the parent was fast-forwarded to a child commit and then force-pushed), "" if there
// is none.
func previousParentHead(ctx context.Context, gitRepo *git.Repository, parent *issues_model.PullRequest, head string) (string, error) {
	comments, err := issues_model.FindComments(ctx, &issues_model.FindCommentsOptions{IssueID: parent.IssueID, Type: issues_model.CommentTypePullRequestPush})
	if err != nil {
		return "", err
	}
	// commits of the parent's own merged former parent may be dropped: they are in its base branch, squashed or not
	former, err := mergedFormerParentHead(ctx, gitRepo, parent)
	if err != nil {
		return "", err
	}
	checked := 0
	for _, c := range slices.Backward(comments) {
		var data issues_model.PushActionContent
		if json.Unmarshal([]byte(c.Content), &data) != nil || !data.IsForcePush || len(data.CommitIDs) != 2 {
			continue
		}
		if isAncestor(ctx, gitRepo.Path, data.CommitIDs[0], head) && inParentHead(ctx, gitRepo.Path, parent, data.CommitIDs[0], former) {
			return data.CommitIDs[0], nil
		}
		if checked++; checked == maxParentForcePushes {
			break
		}
	}
	return "", nil
}

// inParentHead reports whether every commit of old that former (the head of the parent's merged former parent, may be
// "") lacks has an equivalent (same patch ID) in the current head branch of parent, so that dropping old's commits
// loses nothing.
func inParentHead(ctx context.Context, repoPath string, parent *issues_model.PullRequest, old, former string) bool {
	cmd := git.NewCommand(ctx, "cherry").AddDynamicArguments(git.BranchPrefix+parent.HeadBranch, old)
	if former != "" {
		cmd.AddDynamicArguments(former)
	}
	out, _, err := cmd.RunStdString(&git.RunOpts{Dir: repoPath})
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "+") {
			return false
		}
	}
	return true
}
