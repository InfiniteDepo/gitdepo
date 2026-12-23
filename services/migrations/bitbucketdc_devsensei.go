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

	"forgejo.org/models"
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

// bitbucketDevSenseiBranch holds the converted rules file when the default branch refuses a direct commit.
const bitbucketDevSenseiBranch = "gitdepo/devsensei-rules"

// importBitbucketDevSensei converts the devsensei.yaml at the root of an imported repository's default branch into
// .gitdepo/rules.yaml: a commit on the default branch, or a pull request when its protection refuses one. A repository
// that has a rules file already keeps it. The report gets the outcome, and an item for every part of devsensei.yaml
// the rules file can't express exactly.
func importBitbucketDevSensei(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, ritem *BitbucketImportItem, report *BitbucketImportReport) {
	if repo.IsEmpty {
		return
	}
	item := &BitbucketImportItem{Kind: "rules_file", Bitbucket: ritem.Bitbucket + "/" + git_model.DevSenseiPath, Name: repo.FullName() + "/" + git_model.RulesFilePath}
	content, head, found, err := readBitbucketDevSensei(ctx, repo, item)
	if !found {
		return
	}
	report.Items = append(report.Items, item)
	if err != nil {
		item.set(BitbucketFailed, err.Error())
		return
	}
	if item.Status != "" { // the repository has a rules file
		return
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
		report.Items = append(report.Items, note)
	}
	if err != nil {
		item.set(BitbucketFailed, bitbucketEmail.ReplaceAllString(err.Error(), "<e-mail>"))
		return
	}
	status := BitbucketCreated
	if len(notes) > 0 {
		status = BitbucketPartial
	}
	reason, err := commitBitbucketRulesFile(ctx, doer, repo, head, out)
	if err != nil {
		item.set(BitbucketFailed, "converting "+git_model.DevSenseiPath+": "+err.Error())
		return
	}
	if len(notes) > 0 {
		reason += fmt.Sprintf("; %d part(s) of %s not mapped exactly, listed below and at the top of the file", len(notes), git_model.DevSenseiPath)
	}
	item.set(status, reason)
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

// commitBitbucketRulesFile commits the rules file on the default branch as the doer, or, when the branch's protection
// refuses that, on a branch of its own with a pull request into the default branch.
func commitBitbucketRulesFile(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, head string, content []byte) (string, error) {
	opts := func(branch string) *files_service.ChangeRepoFilesOptions {
		return &files_service.ChangeRepoFilesOptions{
			LastCommitID: head,
			OldBranch:    repo.DefaultBranch,
			NewBranch:    branch,
			Message:      "Convert " + git_model.DevSenseiPath + " into " + git_model.RulesFilePath,
			Files:        []*files_service.ChangeRepoFile{{Operation: "create", TreePath: git_model.RulesFilePath, ContentReader: bytes.NewReader(content)}},
		}
	}
	_, err := files_service.ChangeRepoFiles(ctx, repo, doer, opts(repo.DefaultBranch))
	if err == nil {
		return "committed on " + repo.DefaultBranch, nil
	} else if !models.IsErrUserCannotCommit(err) {
		return "", err
	}
	if _, err := files_service.ChangeRepoFiles(ctx, repo, doer, opts(bitbucketDevSenseiBranch)); err != nil {
		return "", err
	}
	issue := &issues_model.Issue{
		RepoID:   repo.ID,
		Repo:     repo,
		Title:    "Convert " + git_model.DevSenseiPath + " into " + git_model.RulesFilePath,
		PosterID: doer.ID,
		Poster:   doer,
		IsPull:   true,
		Content: "The Bitbucket import converted `" + git_model.DevSenseiPath + "`. The comments at the top of `" +
			git_model.RulesFilePath + "` list what it couldn't map exactly: check them before you merge.",
	}
	pr := &issues_model.PullRequest{
		HeadRepoID: repo.ID,
		BaseRepoID: repo.ID,
		HeadBranch: bitbucketDevSenseiBranch,
		BaseBranch: repo.DefaultBranch,
		HeadRepo:   repo,
		BaseRepo:   repo,
		Type:       issues_model.PullRequestGitea,
	}
	if err := pull_service.NewPullRequest(ctx, repo, issue, nil, nil, pr, nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s is protected: pull request #%d from %s", repo.DefaultBranch, issue.Index, bitbucketDevSenseiBranch), nil
}
