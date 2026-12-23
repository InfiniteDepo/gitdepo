// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"

	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"
)

// bitbucketEmail finds the e-mail addresses a note quotes from devsensei.yaml: the report never shows one.
var bitbucketEmail = regexp.MustCompile(`[^\s@'"<>()\[\],:;]+@[^\s@'"<>()\[\],:;]+`)

// bitbucketDevSenseiBranch is the branch the converted rules file is proposed from; "-2", "-3", ... are added when a
// branch of that name exists without an open pull request.
const bitbucketDevSenseiBranch = "gitdepo/devsensei-rules"

const maxBitbucketDevSenseiBranches = 10

// importBitbucketDevSensei adds the outcome of ImportBitbucketDevSensei to the report.
func importBitbucketDevSensei(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, ritem *BitbucketImportItem, report *BitbucketImportReport) {
	report.Items = append(report.Items, ImportBitbucketDevSensei(ctx, doer, repo, ritem.Bitbucket)...)
}

// ImportBitbucketDevSensei converts the devsensei.yaml at the root of the default branch of an imported repository
// (bitbucket is its KEY/slug) into .gitdepo/rules.yaml and proposes it in a pull request into the default branch, as
// the doer. It never commits on the default branch: the import adds Bitbucket's branch restrictions only later. A
// repository that has a rules file already keeps it, and an open pull request of an earlier run is left as it is.
// It returns an item for the outcome and one for every part of devsensei.yaml the rules file can't express exactly,
// none when there is no devsensei.yaml; it never fails the import.
func ImportBitbucketDevSensei(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, bitbucket string) []*BitbucketImportItem {
	if repo.IsEmpty {
		return nil
	}
	item := &BitbucketImportItem{Kind: "rules_file", Bitbucket: bitbucket + "/" + git_model.DevSenseiPath, Name: repo.FullName() + "/" + git_model.RulesFilePath}
	items := []*BitbucketImportItem{item}
	content, head, found, err := readBitbucketDevSensei(ctx, repo, item)
	if !found {
		return nil
	} else if err != nil {
		item.set(BitbucketFailed, err.Error())
		return items
	} else if item.Status != "" { // the repository has a rules file
		return items
	}
	branch, open, err := bitbucketDevSenseiBranchFor(ctx, repo)
	if err != nil {
		item.set(BitbucketFailed, err.Error())
		return items
	} else if open != 0 {
		item.set(BitbucketSkipped, fmt.Sprintf("pull request #%d is open: %s was not converted again", open, git_model.DevSenseiPath))
		return items
	}
	out, notes, err := git_model.ConvertDevSensei(content, func(email string) (string, bool) {
		u, err := user_model.GetUserByEmail(ctx, email)
		if err != nil || !u.IsActive || u.ProhibitLogin || !u.IsIndividual() {
			return "", false
		}
		return u.Name, true
	})
	for _, n := range notes {
		status := BitbucketPartial
		if n.Kind == git_model.DevSenseiNotMapped {
			status = BitbucketSkipped
		}
		note := &BitbucketImportItem{Kind: "devsensei", Bitbucket: item.Bitbucket, Name: bitbucketEmail.ReplaceAllString(n.At, "<e-mail>")}
		note.set(status, bitbucketEmail.ReplaceAllString(n.Kind+": "+n.Text, "<e-mail>"))
		items = append(items, note)
	}
	if err != nil {
		item.set(BitbucketFailed, bitbucketEmail.ReplaceAllString(err.Error(), "<e-mail>"))
		return items
	}
	index, err := proposeBitbucketRulesFile(ctx, doer, repo, head, branch, out)
	if err != nil {
		item.set(BitbucketFailed, "proposing the converted "+git_model.DevSenseiPath+" from "+branch+": "+err.Error())
		return items
	}
	status, reason := BitbucketCreated, fmt.Sprintf("pull request #%d from %s", index, branch)
	if len(notes) > 0 {
		status, reason = BitbucketPartial, reason+"; the parts of "+git_model.DevSenseiPath+" not mapped exactly are listed below and at the top of the file"
	}
	item.set(status, reason)
	return items
}

// bitbucketDevSenseiBranchFor finds the branch to propose the rules file from: the first name of
// bitbucketDevSenseiBranch, -2, -3, ... that has no branch yet. open is the open pull request into the default branch
// from one of the names before it, by its number, if there is one.
func bitbucketDevSenseiBranchFor(ctx context.Context, repo *repo_model.Repository) (branch string, open int64, err error) {
	for i := 1; i <= maxBitbucketDevSenseiBranches; i++ {
		branch = bitbucketDevSenseiBranch
		if i > 1 {
			branch += fmt.Sprintf("-%d", i)
		}
		pr, err := issues_model.GetUnmergedPullRequest(ctx, repo.ID, repo.ID, branch, repo.DefaultBranch, issues_model.PullRequestFlowGithub)
		if err == nil {
			if err := pr.LoadIssue(ctx); err != nil {
				return "", 0, err
			}
			return "", pr.Issue.Index, nil
		} else if !issues_model.IsErrPullRequestNotExist(err) {
			return "", 0, err
		}
		if !git.IsBranchExist(ctx, repo.RepoPath(), branch) {
			return branch, 0, nil
		}
	}
	return "", 0, fmt.Errorf("the branches %s to %s-%d exist: delete the ones you don't need and import again", bitbucketDevSenseiBranch, bitbucketDevSenseiBranch, maxBitbucketDevSenseiBranches)
}

// readBitbucketDevSensei reads devsensei.yaml from the head of the default branch. found is false when there is none;
// item is set to skipped when the branch has a rules file already.
func readBitbucketDevSensei(ctx context.Context, repo *repo_model.Repository, item *BitbucketImportItem) (content []byte, head string, found bool, err error) {
	gitRepo, err := gitrepo.OpenRepository(ctx, repo)
	if err != nil {
		return nil, "", true, err
	}
	defer gitRepo.Close()
	commit, err := gitRepo.GetBranchCommit(repo.DefaultBranch)
	if err != nil {
		return nil, "", true, err
	}
	blob, err := commit.GetBlobByPath(git_model.DevSenseiPath)
	if git.IsErrNotExist(err) {
		return nil, "", false, nil
	} else if err != nil {
		return nil, "", true, err
	}
	if _, err := commit.GetTreeEntryByPath(git_model.RulesFilePath); err != nil && !git.IsErrNotExist(err) {
		return nil, "", true, err
	} else if err == nil {
		item.set(BitbucketSkipped, git_model.RulesFilePath+" is there already: "+git_model.DevSenseiPath+" was not converted")
		return nil, "", true, nil
	}
	rd, _, err := blob.NewReader(git_model.MaxRulesFileSize)
	if errors.As(err, new(git.BlobTooLargeError)) {
		return nil, "", true, fmt.Errorf("%s is larger than %d KiB", git_model.DevSenseiPath, git_model.MaxRulesFileSize>>10)
	} else if err != nil {
		return nil, "", true, err
	}
	defer rd.Close()
	content, err = io.ReadAll(rd)
	return content, commit.ID.String(), true, err
}

// proposeBitbucketRulesFile commits the rules file on a new branch from the head of the default branch, as the doer,
// and opens a pull request from it into the default branch. It returns the pull request's number.
func proposeBitbucketRulesFile(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, head, branch string, content []byte) (int64, error) {
	title := "Convert " + git_model.DevSenseiPath + " into " + git_model.RulesFilePath
	if _, err := files_service.ChangeRepoFiles(ctx, repo, doer, &files_service.ChangeRepoFilesOptions{
		LastCommitID: head,
		OldBranch:    repo.DefaultBranch,
		NewBranch:    branch,
		Message:      title,
		Files:        []*files_service.ChangeRepoFile{{Operation: "create", TreePath: git_model.RulesFilePath, ContentReader: bytes.NewReader(content)}},
	}); err != nil {
		return 0, err
	}
	issue := &issues_model.Issue{
		RepoID:   repo.ID,
		Repo:     repo,
		Title:    title,
		PosterID: doer.ID,
		Poster:   doer,
		IsPull:   true,
		Content: "The Bitbucket import converted `" + git_model.DevSenseiPath + "`. The comments at the top of `" +
			git_model.RulesFilePath + "` list what it couldn't map exactly: check them before you merge.",
	}
	pr := &issues_model.PullRequest{
		HeadRepoID: repo.ID,
		BaseRepoID: repo.ID,
		HeadBranch: branch,
		BaseBranch: repo.DefaultBranch,
		HeadRepo:   repo,
		BaseRepo:   repo,
		Type:       issues_model.PullRequestGitea,
	}
	if err := pull_service.NewPullRequest(ctx, repo, issue, nil, nil, pr, nil); err != nil {
		return 0, err
	}
	return issue.Index, nil
}
