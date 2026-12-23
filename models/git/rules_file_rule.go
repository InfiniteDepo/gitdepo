// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/util"

	lru "github.com/hashicorp/golang-lru/v2"
)

// parsed rules files by blob ID: a blob never changes, so neither does what it parses to
var rulesFileCache = must(lru.New[string, *parsedRulesFile](256))

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

type parsedRulesFile struct {
	file     *RulesFile
	problems []string
}

// GetPullRequestRules returns the rules a pull request into branch must pass: the rules GetMatchedProtectedBranchRules
// returns and, if a rules file applies, the rule it gives as the last one. The file adds a rule, so it can only add
// requirements; every check of the other rules stays. The file is read on every call (its parsed form is cached by
// blob), never kept for a request: a merge in the same request (a stack) can change it.
func GetPullRequestRules(ctx context.Context, repoID int64, branch string) (ProtectedBranchRules, error) {
	rules, err := GetMatchedProtectedBranchRules(ctx, repoID, branch)
	if err != nil {
		return nil, err
	}
	repo, err := repo_model.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return nil, err
	}
	fileRule, err := GetRulesFileRule(ctx, repo, branch)
	if err != nil || fileRule == nil {
		return rules, err
	}
	return append(rules, fileRule), nil
}

// ReadRulesFile reads the rules file of branch, or of the default branch when branch has none. It returns the branch
// the file came from, and an empty one when there is no file. A file over MaxRulesFileSize returns a problem, never
// an error.
func ReadRulesFile(ctx context.Context, repo *repo_model.Repository, branch string) (file *RulesFile, problems []string, from string, err error) {
	if repo.IsEmpty {
		return nil, nil, "", nil //nolint:nilnil // an empty from: no file
	}
	if exists, err := util.IsDir(repo.RepoPath()); err != nil || !exists {
		return nil, nil, "", err // no git data, so no file; nothing can be merged either
	}
	gitRepo, closer, err := gitrepo.RepositoryFromContextOrOpen(ctx, repo)
	if err != nil {
		return nil, nil, "", err
	}
	defer closer.Close()
	for _, from := range []string{branch, repo.DefaultBranch} {
		commit, err := gitRepo.GetBranchCommit(from)
		if git.IsErrNotExist(err) {
			continue
		} else if err != nil {
			return nil, nil, "", err
		}
		blob, err := commit.GetBlobByPath(RulesFilePath)
		if git.IsErrNotExist(err) {
			continue
		} else if err != nil {
			return nil, nil, "", err
		}
		parsed, err := parseRulesBlob(blob)
		if err != nil {
			return nil, nil, "", err
		}
		return parsed.file, parsed.problems, from, nil
	}
	return nil, nil, "", nil //nolint:nilnil // an empty from: no file
}

func parseRulesBlob(blob *git.Blob) (*parsedRulesFile, error) {
	if parsed, ok := rulesFileCache.Get(blob.ID.String()); ok {
		return parsed, nil
	}
	rc, size, err := blob.NewTruncatedReader(MaxRulesFileSize)
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return nil, err
	}
	parsed := &parsedRulesFile{}
	if size > MaxRulesFileSize {
		parsed.problems = []string{fmt.Sprintf("the file is larger than %d KiB", MaxRulesFileSize>>10)}
	} else {
		parsed.file, parsed.problems = ParseRulesFile(content)
	}
	rulesFileCache.Add(blob.ID.String(), parsed)
	return parsed, nil
}

// RulesFileChangeProblems returns the problems of the rules file at commit head (a pull request's head) when the pull
// request changes it: merging it would leave an invalid file on branch. nil when head has no file, the file of branch or
// of the merge base, or a valid one.
func RulesFileChangeProblems(ctx context.Context, repo *repo_model.Repository, branch, head string) ([]string, error) {
	gitRepo, closer, err := gitrepo.RepositoryFromContextOrOpen(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	commit, err := gitRepo.GetCommit(head)
	if err != nil {
		return nil, err
	}
	blob, err := commit.GetBlobByPath(RulesFilePath)
	if git.IsErrNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	// the pull request changes the file when head's differs from the merge base's: a head branch cut before the target
	// branch changed its file still has the old one, which the merge doesn't bring back
	tip, err := gitRepo.GetBranchCommitID(branch)
	if git.IsErrNotExist(err) {
		tip = ""
	} else if err != nil {
		return nil, err
	}
	sameAt := func(commitID string) (bool, error) {
		if commitID == "" {
			return false, nil
		}
		c, err := gitRepo.GetCommit(commitID)
		if err != nil {
			return false, err
		}
		b, err := c.GetBlobByPath(RulesFilePath)
		if git.IsErrNotExist(err) {
			return false, nil
		}
		return err == nil && b.ID.String() == blob.ID.String(), err
	}
	if same, err := sameAt(tip); err != nil || same {
		return nil, err // unchanged: the target branch's own file decides
	}
	if tip != "" {
		mergeBase, err := gitRepo.GetMergeBaseSimple(tip, head)
		if err != nil {
			mergeBase = "" // unrelated histories: the head's file counts as changed
		}
		if same, err := sameAt(mergeBase); err != nil || same {
			return nil, err
		}
	}
	parsed, err := parseRulesBlob(blob)
	if err != nil {
		return nil, err
	}
	return parsed.problems, nil
}

// GetRulesFileRule returns the rule the rules file (see ReadRulesFile) gives pull requests into branch, nil if there
// is no file or no entry of it names branch. An invalid file gives a rule with RulesFileErrors and nothing else.
func GetRulesFileRule(ctx context.Context, repo *repo_model.Repository, branch string) (*ProtectedBranch, error) {
	file, problems, from, err := ReadRulesFile(ctx, repo, branch)
	if err != nil || from == "" {
		return nil, err
	}
	return rulesFileRule(repo, branch, from, file, problems), nil
}

// rulesFileRule builds the rule of GetRulesFileRule without any query: names are only resolved by RulesFileReviewRules.
func rulesFileRule(repo *repo_model.Repository, branch, from string, file *RulesFile, problems []string) *ProtectedBranch {
	pb := &ProtectedBranch{
		RepoID:          repo.ID,
		Repo:            repo,
		RuleName:        RulesFilePath,
		CanPush:         true, // never used for pushes; CanUserPush then asks for write access, as without a rule
		ApplyToAdmins:   true, // a rules file has no admin exemption
		FromRulesFile:   true,
		RulesFileBranch: from,
	}
	if len(problems) > 0 {
		pb.RulesFileErrors = problems
		return pb
	}
	matched := file.applyTo(pb, branch)
	if slices.ContainsFunc(file.DefaultReviewers, func(r RulesReviewers) bool { return matchesBranch(r.Target, branch) }) {
		pb.rulesFile, pb.rulesFileTarget = file, branch // names are looked up only when reviews are requested
	} else if !matched {
		return nil
	}
	return pb
}

// RulesFileReviewRules returns the defaultReviewers entries of the rules file that name the target branch, as approval
// rules that only request reviews; nil for any other rule. Only review requests need them: resolving the names costs
// a lookup per user and team, so merge checks and pages never call it.
func (protectBranch *ProtectedBranch) RulesFileReviewRules(ctx context.Context) ([]*ApprovalRule, error) {
	if protectBranch.rulesFile == nil {
		return nil, nil
	}
	return protectBranch.rulesFile.reviewerRules(ctx, protectBranch.Repo, protectBranch.rulesFileTarget)
}

// applyTo adds the checks of every entry that names branch to pb, the strictest of each: the highest counts, every
// check that one entry turns on, every required build and the strictest approval reset. It reports whether an entry
// names branch.
func (f *RulesFile) applyTo(pb *ProtectedBranch, branch string) bool {
	matched := false
	codeOwners := int64(0)
	for _, b := range f.Branches {
		if !matchesBranch(b.Match, branch) {
			continue
		}
		matched = true
		c := b.Checks
		pb.RequiredApprovals = max(pb.RequiredApprovals, c.MinApprovals)
		codeOwners = max(codeOwners, c.CodeOwnerApprovals)
		pb.IgnoreBotApprovals = pb.IgnoreBotApprovals || c.RequireHumanApproval
		pb.BlockOnRejectedReviews = pb.BlockOnRejectedReviews || c.NoNeedsWork
		pb.BlockOnIncompleteTasks = pb.BlockOnIncompleteTasks || c.TasksResolved
		pb.BlockOnUnresolvedConversations = pb.BlockOnUnresolvedConversations || c.ConversationsResolved
		pb.BlockOnOutdatedBranch = pb.BlockOnOutdatedBranch || c.UpToDate
		if c.BuildsGreen != nil && c.BuildsGreen.Enabled {
			pb.EnableStatusCheck = true
			required := c.BuildsGreen.Required
			if len(required) == 0 {
				required = []string{"*"} // every build, and at least one
			}
			for _, name := range required {
				if !slices.Contains(pb.StatusCheckContexts, name) {
					pb.StatusCheckContexts = append(pb.StatusCheckContexts, name)
				}
			}
		}
		if c.ResetApprovals != "" {
			mode := rulesResetModes[c.ResetApprovals]
			if dismiss, strictest := StrictestDismissMode([]*ProtectedBranch{pb, {DismissStaleApprovals: true, DismissStaleApprovalsMode: mode}}); dismiss {
				pb.DismissStaleApprovals, pb.DismissStaleApprovalsMode = true, strictest
			}
		}
	}
	if codeOwners > 0 {
		pb.rulesFileApprovals = append(pb.rulesFileApprovals, &ApprovalRule{
			Name:              "code owners (" + RulesFilePath + ")",
			RequiredCount:     codeOwners,
			RequireCodeOwners: true,
		})
	}
	return matched
}

// reviewerRules returns the entries of defaultReviewers that name branch, as approval rules that only request
// reviews. A user or team that doesn't exist (any more) is left out: requests are advisory.
func (f *RulesFile) reviewerRules(ctx context.Context, repo *repo_model.Repository, branch string) ([]*ApprovalRule, error) {
	if err := repo.LoadOwner(ctx); err != nil {
		return nil, err
	}
	var rules []*ApprovalRule
	resolved := map[string]resolvedName{} // each name is looked up once, however many entries and groups name it
	for i, r := range f.DefaultReviewers {
		if !matchesBranch(r.Target, branch) {
			continue
		}
		rule := &ApprovalRule{
			Name:                fmt.Sprintf("%s defaultReviewers[%d]", RulesFilePath, i),
			RequestReviews:      true,
			PathPatterns:        strings.Join(r.Paths, ";"),
			SourceBranchPattern: r.Source,
		}
		if r.Pick != nil {
			rule.PickRandom = r.Pick.Random
		}
		var err error
		if rule.UserIDs, rule.TeamIDs, err = f.resolveNames(ctx, repo, r.Reviewers, resolved); err != nil {
			return nil, err
		}
		if len(rule.UserIDs)+len(rule.TeamIDs) > 0 {
			rules = append(rules, rule)
		}
	}
	return rules, nil
}

type resolvedName struct {
	userID, teamID int64 // both 0: the name stands for nobody
}

// resolveNames returns the users and teams names ("@user", "@org/team" of the repository's owner, "@@group") stand
// for. A name that stands for none is left out. resolved holds the names looked up so far; validate caps their number.
func (f *RulesFile) resolveNames(ctx context.Context, repo *repo_model.Repository, names []string, resolved map[string]resolvedName) (userIDs, teamIDs []int64, err error) {
	var expanded []string
	for _, name := range names {
		if group, ok := strings.CutPrefix(name, "@@"); ok {
			expanded = append(expanded, f.Groups[group]...)
		} else {
			expanded = append(expanded, name)
		}
	}
	for _, name := range expanded {
		key := strings.ToLower(name)
		r, ok := resolved[key]
		if !ok {
			if r, err = resolveName(ctx, repo, name); err != nil {
				return nil, nil, err
			}
			resolved[key] = r
		}
		if r.teamID != 0 && !slices.Contains(teamIDs, r.teamID) {
			teamIDs = append(teamIDs, r.teamID)
		}
		if r.userID != 0 && !slices.Contains(userIDs, r.userID) {
			userIDs = append(userIDs, r.userID)
		}
	}
	return userIDs, teamIDs, nil
}

func resolveName(ctx context.Context, repo *repo_model.Repository, name string) (resolvedName, error) {
	owner, team, isTeam := strings.Cut(strings.TrimPrefix(name, "@"), "/")
	if isTeam {
		if !repo.Owner.IsOrganization() || !strings.EqualFold(owner, repo.Owner.Name) {
			return resolvedName{}, nil
		}
		t, err := organization.GetTeam(ctx, repo.OwnerID, team)
		if organization.IsErrTeamNotExist(err) {
			return resolvedName{}, nil
		} else if err != nil {
			return resolvedName{}, err
		}
		return resolvedName{teamID: t.ID}, nil
	}
	u, err := user_model.GetUserByName(ctx, owner)
	if user_model.IsErrUserNotExist(err) || err == nil && !u.IsIndividual() {
		return resolvedName{}, nil
	} else if err != nil {
		return resolvedName{}, err
	}
	return resolvedName{userID: u.ID}, nil
}
