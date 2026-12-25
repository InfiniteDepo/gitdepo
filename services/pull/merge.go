// Copyright 2019 The Gitea Authors.
// All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	"forgejo.org/modules/references"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	issue_service "forgejo.org/services/issue"
	notify_service "forgejo.org/services/notify"
)

var mergeMessageTemplates = make(map[repo_model.MergeStyle]string, len(repo_model.MergeStyles))

func LoadMergeMessageTemplates() error {
	// Load templates for all known merge styles
	for _, mergeStyle := range repo_model.MergeStyles {
		templateFilename := filepath.Join(
			setting.CustomPath,
			"default_merge_message",
			fmt.Sprintf("%s_TEMPLATE.md", strings.ToUpper(string(mergeStyle))),
		)

		content, err := os.ReadFile(templateFilename)
		if err == nil {
			mergeMessageTemplates[mergeStyle] = string(content)
		} else if os.IsNotExist(err) {
			// The file no longer exists, so delete any previous content
			delete(mergeMessageTemplates, mergeStyle)
		} else {
			return err
		}
	}
	return nil
}

// getMergeMessage composes the message used when merging a pull request.
func getMergeMessage(ctx context.Context, baseGitRepo *git.Repository, pr *issues_model.PullRequest, mergeStyle repo_model.MergeStyle, extraVars map[string]string) (message, body string, err error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return "", "", err
	}
	if err := pr.LoadHeadRepo(ctx); err != nil {
		return "", "", err
	}
	if err := pr.LoadIssue(ctx); err != nil {
		return "", "", err
	}
	if err := pr.Issue.LoadPoster(ctx); err != nil {
		return "", "", err
	}
	if err := pr.Issue.LoadRepo(ctx); err != nil {
		return "", "", err
	}

	isExternalTracker := pr.BaseRepo.UnitEnabled(ctx, unit.TypeExternalTracker)
	issueReference := "#"
	if isExternalTracker {
		issueReference = "!"
	}

	reviewedOn := fmt.Sprintf("Reviewed-on: %s", pr.Issue.HTMLURL())
	reviewedBy := pr.GetApprovers(ctx)

	body = fmt.Sprintf("%s\n%s", reviewedOn, reviewedBy)

	// Squash merge has a different from other styles.
	if mergeStyle == repo_model.MergeStyleSquash {
		message = fmt.Sprintf("%s (%s%d)", pr.Issue.Title, issueReference, pr.Issue.Index)
	} else if pr.BaseRepoID == pr.HeadRepoID {
		message = fmt.Sprintf("Merge pull request '%s' (%s%d) from %s into %s", pr.Issue.Title, issueReference, pr.Issue.Index, pr.HeadBranch, pr.BaseBranch)
	} else if pr.HeadRepo == nil {
		message = fmt.Sprintf("Merge pull request '%s' (%s%d) from <deleted>:%s into %s", pr.Issue.Title, issueReference, pr.Issue.Index, pr.HeadBranch, pr.BaseBranch)
	} else {
		message = fmt.Sprintf("Merge pull request '%s' (%s%d) from %s:%s into %s", pr.Issue.Title, issueReference, pr.Issue.Index, pr.HeadRepo.FullName(), pr.HeadBranch, pr.BaseBranch)
	}

	if mergeStyle != "" {
		commit, err := baseGitRepo.GetBranchCommit(pr.BaseRepo.DefaultBranch)
		if err != nil {
			return "", "", err
		}

		templateFilepathForgejo := fmt.Sprintf(".forgejo/default_merge_message/%s_TEMPLATE.md", strings.ToUpper(string(mergeStyle)))
		templateFilepathGitea := fmt.Sprintf(".gitea/default_merge_message/%s_TEMPLATE.md", strings.ToUpper(string(mergeStyle)))

		templateContent, err := commit.GetFileContent(templateFilepathForgejo, setting.Repository.PullRequest.DefaultMergeMessageSize)
		if _, ok := err.(git.ErrNotExist); ok {
			templateContent, err = commit.GetFileContent(templateFilepathGitea, setting.Repository.PullRequest.DefaultMergeMessageSize)
		}

		if _, ok := err.(git.ErrNotExist); ok {
			if preloadedContent, ok := mergeMessageTemplates[mergeStyle]; ok {
				templateContent, err = preloadedContent, nil
			}
		}

		if err != nil {
			if !git.IsErrNotExist(err) {
				return "", "", err
			}
		} else {
			vars := map[string]string{
				"BaseRepoOwnerName":      pr.BaseRepo.OwnerName,
				"BaseRepoName":           pr.BaseRepo.Name,
				"BaseBranch":             pr.BaseBranch,
				"HeadRepoOwnerName":      "",
				"HeadRepoName":           "",
				"HeadBranch":             pr.HeadBranch,
				"PullRequestTitle":       pr.Issue.Title,
				"PullRequestDescription": pr.Issue.Content,
				"PullRequestPosterName":  pr.Issue.Poster.Name,
				"PullRequestIndex":       strconv.FormatInt(pr.Index, 10),
				"PullRequestReference":   fmt.Sprintf("%s%d", issueReference, pr.Index),
				"ReviewedOn":             reviewedOn,
				"ReviewedBy":             reviewedBy,
			}
			if pr.HeadRepo != nil {
				vars["HeadRepoOwnerName"] = pr.HeadRepo.OwnerName
				vars["HeadRepoName"] = pr.HeadRepo.Name
			}
			maps.Copy(vars, extraVars)
			refs, err := pr.ResolveCrossReferences(ctx)
			if err == nil {
				closeIssueIndexes := make([]string, 0, len(refs))
				closeWord := "close"
				if len(setting.Repository.PullRequest.CloseKeywords) > 0 {
					closeWord = setting.Repository.PullRequest.CloseKeywords[0]
				}
				for _, ref := range refs {
					if ref.RefAction == references.XRefActionCloses {
						if err := ref.LoadIssue(ctx); err != nil {
							return "", "", err
						}
						closeIssueIndexes = append(closeIssueIndexes, fmt.Sprintf("%s %s%d", closeWord, issueReference, ref.Issue.Index))
					}
				}
				if len(closeIssueIndexes) > 0 {
					vars["ClosingIssues"] = strings.Join(closeIssueIndexes, ", ")
				} else {
					vars["ClosingIssues"] = ""
				}
			}
			return expandDefaultMergeMessage(templateContent, vars, message, body)
		}
	}

	if mergeStyle == repo_model.MergeStyleRebase {
		// for fast-forward rebase, do not amend the last commit if there is no template
		return "", "", nil
	}

	return message, body, nil
}

func expandDefaultMergeMessage(template string, vars map[string]string, message, body string) (finalMessage, finalBody string, err error) {
	if template == "" {
		return message, body, nil
	}
	mapping := func(s string) string { return vars[s] }
	if splits := strings.SplitN(template, "\n", 2); len(splits) == 2 {
		var templateTitle string
		var templateBody string
		if len(splits[0]) == 0 {
			templateTitle = message
		} else {
			templateTitle = os.Expand(strings.TrimSpace(splits[0]), mapping)
		}
		if len(splits[1]) == 0 {
			templateBody = body
		} else {
			templateBody = os.Expand(strings.TrimRightFunc(splits[1], unicode.IsSpace), mapping)
		}
		return templateTitle, templateBody, nil
	}
	return os.Expand(strings.TrimSpace(template), mapping), body, nil
}

// GetDefaultMergeMessage returns default message used when merging pull request
func GetDefaultMergeMessage(ctx context.Context, baseGitRepo *git.Repository, pr *issues_model.PullRequest, mergeStyle repo_model.MergeStyle) (message, body string, err error) {
	return getMergeMessage(ctx, baseGitRepo, pr, mergeStyle, nil)
}

type withoutMergeForwardKey struct{}

// WithoutMergeForward marks a merge, or a scheduled auto merge, made with ctx as one that is not merged forward.
func WithoutMergeForward(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutMergeForwardKey{}, true)
}

// MergeForwardSkipped reports whether ctx comes from WithoutMergeForward.
func MergeForwardSkipped(ctx context.Context) bool {
	skipped, _ := ctx.Value(withoutMergeForwardKey{}).(bool)
	return skipped
}

// Merge merges pull request to base repository.
// Caller should check PR is ready to be merged (review and status checks)
func Merge(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User, baseGitRepo *git.Repository, mergeStyle repo_model.MergeStyle, expectedHeadCommitID, message string, wasAutoMerged bool) error {
	// the base repository takes the merge: a storage switch waits for it (its paths are read below, once held). The
	// write lock comes before the pull request's: one order everywhere (see repo_module.LockWrite).
	ctx, unlock, err := repo_module.LockWrite(ctx, &repo_model.Repository{ID: pr.BaseRepoID})
	if err != nil {
		return err
	}
	defer unlock()
	ctx, release, err := lockPull(ctx, pr.ID)
	if err != nil {
		return err
	}
	defer release()

	pr, err = issues_model.GetPullRequestByID(ctx, pr.ID)
	if err != nil {
		log.Error("Unable to load pull request itself: %v", err)
		return fmt.Errorf("unable to load pull request itself: %w", err)
	}
	// merges into one branch run one after another: the later one builds on the earlier one's result instead of losing
	// the push race (merges held back by a storage switch all resume at once). The branch is the reloaded one: a
	// retarget takes the pull request's lock, held here.
	ctx, releaseBase, err := globallock.Lock(ctx, fmt.Sprintf("pull_merge_%d_%s", pr.BaseRepoID, pr.BaseBranch))
	if err != nil {
		return err
	}
	defer releaseBase()

	if pr.HasMerged {
		return models.ErrPullRequestHasMerged{
			ID:         pr.ID,
			IssueID:    pr.IssueID,
			HeadRepoID: pr.HeadRepoID,
			BaseRepoID: pr.BaseRepoID,
			HeadBranch: pr.HeadBranch,
			BaseBranch: pr.BaseBranch,
		}
	}

	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("Unable to load issue: %v", err)
		return fmt.Errorf("unable to load issue: %w", err)
	} else if err := pr.LoadBaseRepo(ctx); err != nil {
		log.Error("Unable to load base repo: %v", err)
		return fmt.Errorf("unable to load base repo: %w", err)
	} else if err := pr.LoadHeadRepo(ctx); err != nil {
		log.Error("Unable to load head repo: %v", err)
		return fmt.Errorf("unable to load head repo: %w", err)
	}

	// the one decision on merge styles: the matching branch rules, else the repository's setting
	if err := CheckMergeStyle(ctx, pr, mergeStyle); err != nil {
		return err
	}

	if TestHookBeforeHeadPin != nil {
		TestHookBeforeHeadPin(ctx, pr)
	}
	// every path (web, API, auto merge, stack) merges the head the checks read, never one the client names: a given
	// head only has to agree with it, and the merge refuses when the head branch is not at it
	head, err := issues_model.PullHeadCommitID(ctx, pr)
	if err != nil {
		return fmt.Errorf("unable to read the head of %v: %w", pr, err)
	}
	if expectedHeadCommitID != "" && expectedHeadCommitID != head {
		return models.ErrSHADoesNotMatch{GivenSHA: expectedHeadCommitID, CurrentSHA: head}
	}
	expectedHeadCommitID = head

	defer func() {
		AddTestPullRequestTask(ctx, doer, pr.BaseRepo.ID, pr.BaseBranch, false, "", "", 0)
	}()

	_, err = doMergeAndPush(ctx, pr, doer, mergeStyle, expectedHeadCommitID, message, private.PushTriggerPRMergeToBase)
	if err != nil {
		return err
	}
	return afterMerge(ctx, pr, doer, wasAutoMerged)
}

// TestHookBeforeHeadPin runs between the checks and the pin, so a test can move the head there.
var TestHookBeforeHeadPin func(ctx context.Context, pr *issues_model.PullRequest)

// afterMerge notifies about the merge of pr, which the post-receive hook recorded, and closes the issues it references
func afterMerge(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User, wasAutoMerged bool) error {
	// reload pull request because it has been updated by post receive hook
	pr, err := issues_model.GetPullRequestByID(ctx, pr.ID)
	if err != nil {
		return err
	}

	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("LoadIssue %-v: %v", pr, err)
	}

	if err := pr.Issue.LoadRepo(ctx); err != nil {
		log.Error("pr.Issue.LoadRepo %-v: %v", pr, err)
	}
	if err := pr.Issue.Repo.LoadOwner(ctx); err != nil {
		log.Error("LoadOwner for %-v: %v", pr, err)
	}

	if wasAutoMerged {
		notify_service.AutoMergePullRequest(ctx, doer, pr)
	} else {
		notify_service.MergePullRequest(ctx, doer, pr)
	}

	// Reset cached commit count
	cache.Remove(pr.Issue.Repo.GetCommitsCountCacheKey(pr.BaseBranch, true))

	createRevertedComment(ctx, pr, doer)
	return handleCloseCrossReferences(ctx, pr, doer)
}

// createRevertedComment adds a timeline entry to the pull request that the merged pr reverts, if any.
func createRevertedComment(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User) {
	issueID, err := issues_model.GetRevertedIssueID(ctx, pr.IssueID)
	if err != nil {
		log.Error("GetRevertedIssueID for %-v: %v", pr, err)
		return
	} else if issueID == 0 {
		return
	}
	issue, err := issues_model.GetIssueByID(ctx, issueID)
	if err == nil {
		err = issue.LoadRepo(ctx)
	}
	if err == nil {
		_, err = issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
			Type:       issues_model.CommentTypeReverted,
			Doer:       doer,
			Repo:       issue.Repo,
			Issue:      issue,
			RefRepoID:  pr.BaseRepoID,
			RefIssueID: pr.IssueID,
			RefIsPull:  true,
		})
	}
	if err != nil {
		log.Error("CreateComment reverted for %-v: %v", pr, err)
	}
}

func handleCloseCrossReferences(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User) error {
	// Resolve cross references
	refs, err := pr.ResolveCrossReferences(ctx)
	if err != nil {
		log.Error("ResolveCrossReferences: %v", err)
		return nil
	}

	for _, ref := range refs {
		if err = ref.LoadIssue(ctx); err != nil {
			return err
		}
		if err = ref.Issue.LoadRepo(ctx); err != nil {
			return err
		}
		isClosed := ref.RefAction == references.XRefActionCloses
		if isClosed != ref.Issue.IsClosed {
			if err = issue_service.ChangeStatus(ctx, ref.Issue, doer, &issues_model.PRNotificationInfo{MergedCommitID: pr.MergedCommitID}, isClosed); err != nil {
				// Allow ErrDependenciesLeft
				if !issues_model.IsErrDependenciesLeft(err) {
					return err
				}
			}
		}
	}
	return nil
}

// doMergeAndPush performs the merge operation without changing any pull information in database and pushes it up to the base repository
func doMergeAndPush(ctx context.Context, pr *issues_model.PullRequest, doer *user_model.User, mergeStyle repo_model.MergeStyle, expectedHeadCommitID, message string, pushTrigger private.PushTrigger) (string, error) { //nolint:unparam
	// Clone base repo.
	mergeCtx, cancel, err := createTemporaryRepoForMerge(ctx, pr, doer, expectedHeadCommitID)
	if err != nil {
		return "", err
	}
	defer cancel()

	if err := doMergeStyle(mergeCtx, mergeStyle, message); err != nil {
		return "", err
	}

	// OK we should cache our current head and origin/headbranch
	mergeHeadSHA, err := git.GetFullCommitID(ctx, mergeCtx.tmpBasePath, "HEAD")
	if err != nil {
		return "", fmt.Errorf("Failed to get full commit id for HEAD: %w", err)
	}
	mergeBaseSHA, err := git.GetFullCommitID(ctx, mergeCtx.tmpBasePath, "original_"+baseBranch)
	if err != nil {
		return "", fmt.Errorf("Failed to get full commit id for origin/%s: %w", pr.BaseBranch, err)
	}
	mergeCommitID, err := git.GetFullCommitID(ctx, mergeCtx.tmpBasePath, baseBranch)
	if err != nil {
		return "", fmt.Errorf("Failed to get full commit id for the new merge: %w", err)
	}

	// Now it's questionable about where this should go - either after or before the push
	// I think in the interests of data safety - failures to push to the lfs should prevent
	// the merge as you can always remerge.
	if setting.LFS.StartServer {
		if err := LFSPush(ctx, mergeCtx.tmpBasePath, mergeHeadSHA, mergeBaseSHA, pr); err != nil {
			return "", err
		}
	}

	var headUser *user_model.User
	err = pr.HeadRepo.LoadOwner(ctx)
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			log.Error("Can't find user: %d for head repository in %-v: %v", pr.HeadRepo.OwnerID, pr, err)
			return "", err
		}
		log.Warn("Can't find user: %d for head repository in %-v - defaulting to doer: %s - %v", pr.HeadRepo.OwnerID, pr, doer.Name, err)
		headUser = doer
	} else {
		headUser = pr.HeadRepo.Owner
	}

	mergeCtx.env = repo_module.FullPushingEnvironment(
		ctx,
		headUser,
		doer,
		pr.BaseRepo,
		pr.BaseRepo.Name,
		pr.ID,
	)

	mergeCtx.env = append(mergeCtx.env, private.EnvPushTrigger+"="+string(pushTrigger))
	pushCmd := git.NewCommand(ctx, "push", "origin").AddDynamicArguments(baseBranch + ":" + git.BranchPrefix + pr.BaseBranch)

	// Push back to upstream.
	// This cause an api call to "/api/internal/hook/post-receive/...",
	// If it's merge, all db transaction and operations should be there but not here to prevent deadlock.
	if err := pushCmd.Run(mergeCtx.RunOpts()); err != nil {
		if strings.Contains(mergeCtx.errbuf.String(), "non-fast-forward") {
			return "", &git.ErrPushOutOfDate{
				StdOut: mergeCtx.outbuf.String(),
				StdErr: mergeCtx.errbuf.String(),
				Err:    err,
			}
		} else if strings.Contains(mergeCtx.errbuf.String(), "! [remote rejected]") {
			err := &git.ErrPushRejected{
				StdOut: mergeCtx.outbuf.String(),
				StdErr: mergeCtx.errbuf.String(),
				Err:    err,
			}
			err.GenerateMessage()
			return "", err
		}
		return "", fmt.Errorf("git push: %s", mergeCtx.errbuf.String())
	}
	mergeCtx.outbuf.Reset()
	mergeCtx.errbuf.Reset()

	return mergeCommitID, nil
}

// doMergeStyle merges the commits of the temporary repository with mergeStyle
func doMergeStyle(mergeCtx *mergeContext, mergeStyle repo_model.MergeStyle, message string) error {
	switch mergeStyle {
	case repo_model.MergeStyleMerge:
		return doMergeStyleMerge(mergeCtx, message)
	case repo_model.MergeStyleRebase, repo_model.MergeStyleRebaseMerge:
		return doMergeStyleRebase(mergeCtx, mergeStyle, message)
	case repo_model.MergeStyleSquash:
		return doMergeStyleSquash(mergeCtx, message)
	case repo_model.MergeStyleFastForwardOnly:
		return doMergeStyleFastForwardOnly(mergeCtx)
	default:
		return models.ErrInvalidMergeStyle{ID: mergeCtx.pr.BaseRepo.ID, Style: mergeStyle}
	}
}

func commitAndSignNoAuthor(ctx *mergeContext, message string) error {
	cmdCommit := git.NewCommand(ctx, "commit").AddOptionFormat("--message=%s", message)
	if ctx.signKeyID == "" {
		cmdCommit.AddArguments("--no-gpg-sign")
	} else {
		cmdCommit.AddOptionFormat("-S%s", ctx.signKeyID)
	}
	if err := cmdCommit.Run(ctx.RunOpts()); err != nil {
		log.Error("git commit %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), ctx.errbuf.String())
		return fmt.Errorf("git commit %v: %w\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), ctx.errbuf.String())
	}
	return nil
}

func runMergeCommand(ctx *mergeContext, mergeStyle repo_model.MergeStyle, cmd *git.Command) error {
	if err := cmd.Run(ctx.RunOpts()); err != nil {
		// Merge will leave a MERGE_HEAD file in the .git folder if there is a conflict
		if _, statErr := os.Stat(filepath.Join(ctx.tmpBasePath, ".git", "MERGE_HEAD")); statErr == nil {
			// We have a merge conflict error
			log.Debug("MergeConflict %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), ctx.errbuf.String())
			return models.ErrMergeConflicts{
				Style:  mergeStyle,
				StdOut: ctx.outbuf.String(),
				StdErr: ctx.errbuf.String(),
				Err:    err,
			}
		} else if strings.Contains(ctx.errbuf.String(), "refusing to merge unrelated histories") {
			log.Debug("MergeUnrelatedHistories %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), ctx.errbuf.String())
			return models.ErrMergeUnrelatedHistories{
				Style:  mergeStyle,
				StdOut: ctx.outbuf.String(),
				StdErr: ctx.errbuf.String(),
				Err:    err,
			}
		} else if mergeStyle == repo_model.MergeStyleFastForwardOnly && strings.Contains(ctx.errbuf.String(), "Not possible to fast-forward, aborting") {
			log.Debug("MergeDivergingFastForwardOnly %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), ctx.errbuf.String())
			return models.ErrMergeDivergingFastForwardOnly{
				StdOut: ctx.outbuf.String(),
				StdErr: ctx.errbuf.String(),
				Err:    err,
			}
		}
		log.Error("git merge %-v: %v\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), ctx.errbuf.String())
		return fmt.Errorf("git merge %v: %w\n%s\n%s", ctx.pr, err, ctx.outbuf.String(), ctx.errbuf.String())
	}
	ctx.outbuf.Reset()
	ctx.errbuf.Reset()

	return nil
}

var escapedSymbols = regexp.MustCompile(`([*[?! \\])`)

// IsUserAllowedToMerge check if user is allowed to merge PR with given permissions and branch protections
func IsUserAllowedToMerge(ctx context.Context, pr *issues_model.PullRequest, p access_model.Permission, user *user_model.User) (bool, error) {
	if user == nil {
		return false, nil
	}

	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, pr.BaseRepoID, pr.BaseBranch)
	if err != nil {
		return false, err
	}
	if len(rules) == 0 {
		return p.CanWrite(unit.TypeCode), nil
	}
	for _, pb := range rules {
		if !git_model.IsUserMergeWhitelisted(ctx, pb, user.ID, p) {
			return false, nil
		}
	}
	return true, nil
}

// CheckPullBranchProtections checks whether the PR is ready to be merged (reviews and status checks) under every
// matching rule, except the rules exempt (may be nil) returns true for.
// Returns the failing protected branch rule when `ErrDisallowedToMerge` is returned as error.
func CheckPullBranchProtections(ctx context.Context, pr *issues_model.PullRequest, skipProtectedFilesCheck bool, exempt func(*git_model.ProtectedBranch) bool) (protectedBranchRule *git_model.ProtectedBranch, err error) {
	var vetoErr error
	if err := pullBranchProtectionChecks(ctx, pr, skipProtectedFilesCheck, exempt, func(pb *git_model.ProtectedBranch, err error) bool {
		protectedBranchRule, vetoErr = pb, err
		return false
	}); err != nil {
		return nil, err
	}
	return protectedBranchRule, vetoErr
}

// pullBranchProtectionChecks passes every check of the matching rules (except those exempt returns true for) that
// blocks the merge of pr to veto, as models.ErrDisallowedToMerge, until veto returns false.
func pullBranchProtectionChecks(ctx context.Context, pr *issues_model.PullRequest, skipProtectedFilesCheck bool, exempt func(*git_model.ProtectedBranch) bool, veto func(*git_model.ProtectedBranch, error) bool) error {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return fmt.Errorf("LoadBaseRepo: %w", err)
	}

	rules, err := git_model.GetPullRequestRules(ctx, pr.BaseRepoID, pr.BaseBranch)
	if err != nil {
		return fmt.Errorf("LoadProtectedBranch: %v", err)
	}
	// a pull request that changes the rules file to an invalid one would block every merge into the branch after it
	if problems, err := HeadRulesFileProblems(ctx, pr); err != nil {
		return err
	} else if len(problems) > 0 {
		pb := &git_model.ProtectedBranch{RepoID: pr.BaseRepoID, Repo: pr.BaseRepo, RuleName: git_model.RulesFilePath, FromRulesFile: true, ApplyToAdmins: true}
		if !veto(pb, models.ErrDisallowedToMerge{
			Check:   VetoRulesFileChange,
			Reason:  fmt.Sprintf("This pull request changes the rules file %s to an invalid one", git_model.RulesFilePath),
			Details: strings.Join(problems, "; "),
		}) {
			return nil
		}
	}
	queued := git_model.MergeQueueRule(rules) != nil
	for _, pb := range rules {
		// a rules file has no exemption: it only adds checks, an admin changes it on the target branch
		if exempt != nil && !pb.FromRulesFile && exempt(pb) {
			continue
		}
		goOn := true
		if err := checkPullBranchProtection(ctx, pr, pb, skipProtectedFilesCheck, queued, func(check, reason string) bool {
			disallowed := models.ErrDisallowedToMerge{Check: check, Reason: reason}
			if check == VetoRulesFile {
				disallowed.Details = strings.Join(pb.RulesFileErrors, "; ")
			}
			goOn = veto(pb, disallowed)
			return goOn
		}); err != nil {
			return err
		}
		if !goOn {
			return nil
		}
	}
	return nil
}

// withPusherNote says why approvals do not count because of who pushed to the pull request.
func withPusherNote(ctx context.Context, pb *git_model.ProtectedBranch, pr *issues_model.PullRequest, reason string) string {
	block, err := PusherBlock(ctx, pb, pr)
	if err != nil {
		log.Error("PusherBlock for %-v: %v", pr, err)
		return reason
	}
	switch block {
	case PusherBlockDeployKey:
		return reason + " (a push to this pull request has no recorded person, so approvals can't be checked)"
	case PusherBlockUnchecked:
		return reason + " (who pushed to this pull request can't be checked, so approvals can't be counted)"
	}
	pushed, err := PusherApprovers(ctx, pb, pr)
	if err != nil {
		log.Error("PusherApprovers for %-v: %v", pr, err)
		return reason
	}
	switch len(pushed) {
	case 0:
		return reason
	case 1:
		return reason + " (1 approval of a user who pushed to this pull request does not count)"
	}
	return fmt.Sprintf("%s (%d approvals of users who pushed to this pull request do not count)", reason, len(pushed))
}

func checkPullBranchProtection(ctx context.Context, pr *issues_model.PullRequest, pb *git_model.ProtectedBranch, skipProtectedFilesCheck, queued bool, veto func(check, reason string) bool) error {
	if len(pb.RulesFileErrors) > 0 {
		// the problems quote the file: pullBranchProtectionChecks passes them as Details, for code readers only
		veto(VetoRulesFile, fmt.Sprintf("The rules file %s of the branch %s is invalid", git_model.RulesFilePath, pb.RulesFileBranch))
		return nil // an invalid file sets no other check
	}

	isPass, err := isPullCommitStatusPass(ctx, pr, pb)
	if errors.Is(err, ErrHeadBranchMissing) {
		if !veto(VetoHeadBranchMissing, "The head branch does not exist") {
			return nil
		}
	} else if err != nil {
		return err
	} else if !isPass && !veto(VetoStatusChecks, "Not all required status checks successful") {
		return nil
	}

	if !issues_model.HasEnoughApprovals(ctx, pb, pr) && !veto(VetoApprovals, withPusherNote(ctx, pb, pr, "Does not have enough approvals")) {
		return nil
	}
	statuses, err := EvaluateApprovalRules(ctx, pb, pr)
	if err != nil {
		return fmt.Errorf("EvaluateApprovalRules: %w", err)
	}
	for _, s := range statuses {
		if !s.Satisfied && !veto(VetoApprovalRules, withPusherNote(ctx, pb, pr, s.Reason())) {
			return nil
		}
	}
	labelStatuses, err := EvaluateReviewLabelRequirements(ctx, pb, pr)
	if err != nil {
		return fmt.Errorf("EvaluateReviewLabelRequirements: %w", err)
	}
	for _, s := range labelStatuses {
		if !s.Satisfied && !veto(VetoReviewLabels, s.Reason()) {
			return nil
		}
	}
	if issues_model.MergeBlockedByRejectedReview(ctx, pb, pr) && !veto(VetoRequestedChanges, "There are requested changes") {
		return nil
	}
	if issues_model.MergeBlockedByOfficialReviewRequests(ctx, pb, pr) && !veto(VetoReviewRequests, "There are official review requests") {
		return nil
	}

	if issues_model.MergeBlockedByOutdatedBranch(pb, pr, queued) && !veto(VetoOutdatedBranch, "The head branch is behind the base branch") {
		return nil
	}

	if issues_model.MergeBlockedByUnresolvedConversations(ctx, pb, pr) && !veto(VetoUnresolvedConversations, "There are unresolved conversations") {
		return nil
	}

	if issues_model.MergeBlockedByIncompleteTasks(ctx, pb, pr) && !veto(VetoIncompleteTasks, "There are incomplete tasks") {
		return nil
	}

	if skipProtectedFilesCheck {
		return nil
	}

	if pb.MergeBlockedByProtectedFiles(pb.ChangedProtectedFiles(pr.ChangedProtectedFiles)) {
		veto(VetoProtectedFiles, "Changed protected files")
	}

	return nil
}

// HeadRulesFileProblems returns the problems of the rules file of pr's head when pr changes it (see
// git_model.RulesFileChangeProblems), nil when it doesn't or the new file is valid.
func HeadRulesFileProblems(ctx context.Context, pr *issues_model.PullRequest) ([]string, error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, err
	}
	head, err := issues_model.PullHeadCommitID(ctx, pr)
	if git.IsErrNotExist(err) || err == nil && head == "" {
		return nil, nil // no head: the head branch check vetoes
	} else if err != nil {
		return nil, err
	}
	return git_model.RulesFileChangeProblems(ctx, pr.BaseRepo, pr.BaseBranch, head)
}
