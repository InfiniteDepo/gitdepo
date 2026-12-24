// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"fmt"
	"strings"
	"time"

	admin_model "forgejo.org/models/admin"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	base "forgejo.org/modules/migration"
	"forgejo.org/modules/structs"
	issue_service "forgejo.org/services/issue"
	repo_service "forgejo.org/services/repository"
)

// BitbucketResumed is the planned status of a repository whose import an earlier run left partial; the run continues
// it where it stopped.
const BitbucketResumed = "resumed"

// bitbucketResume moves the cursor of one repository while it is migrated: to the pull request phase when the git
// data is in, and to the last pull request of a batch once the batch, its comments and its reviews are stored.
type bitbucketResume struct {
	ctx    context.Context // not cancelled with the run, so a completed batch is always recorded
	cursor *repo_model.BitbucketImportCursor
	last   int64 // the highest pull request ID the downloader handed out
	listed int64 // the cursor of this run's pull request listing (bitbucketListedSince)
	err    error // a cursor update failed: the migration stops at the next page
}

type bitbucketResumeKey struct{}

func withBitbucketResume(ctx context.Context, r *bitbucketResume) context.Context {
	return context.WithValue(ctx, bitbucketResumeKey{}, r)
}

func bitbucketResumeFrom(ctx context.Context) *bitbucketResume {
	r, _ := ctx.Value(bitbucketResumeKey{}).(*bitbucketResume)
	return r
}

// messenger follows the progress messages of migrateRepository: "pulls" comes after the git data, "pulls.progress"
// after each complete batch of pull requests.
func (r *bitbucketResume) messenger(key string, _ ...any) {
	if r.err != nil {
		return
	}
	switch key {
	case "migrate.in_progress.pulls":
		if r.cursor.Phase == repo_model.BitbucketPhaseGit {
			r.move(repo_model.BitbucketPhasePullRequests, r.cursor.PullRequest)
		}
	case "migrate.in_progress.pulls.progress":
		if r.last > r.cursor.PullRequest {
			r.move(r.cursor.Phase, r.last)
		}
	}
}

func (r *bitbucketResume) move(phase string, pr int64) {
	old := *r.cursor
	r.cursor.Phase, r.cursor.PullRequest = phase, pr
	if r.cursor.PullUpdated == 0 { // of the first run that stored pull requests: they changed after it if at all
		r.cursor.PullUpdated = r.listed
	}
	if r.err = repo_model.UpdateBitbucketImportCursor(r.ctx, r.cursor); r.err != nil {
		*r.cursor = old
	}
}

// describe says where a resumed import continues.
func describeBitbucketCursor(c *repo_model.BitbucketImportCursor) string {
	switch c.Phase {
	case repo_model.BitbucketPhasePullRequests:
		if c.PullRequest > 0 {
			return fmt.Sprintf("resumed after pull request #%d", c.PullRequest)
		}
		return "resumed at the pull requests"
	case repo_model.BitbucketPhaseStatuses:
		return "resumed at the build statuses"
	}
	return "resumed at the git data"
}

// planBitbucketResume finds the partial import of a repository that an earlier run left, and sets it as ritem's
// repository: the repository of its cursor, or, when the run stopped before recording it, the repository being
// migrated at its path from the same Bitbucket repository. It sets nothing when there is nothing to resume, and returns
// an error text when the partial repository has since left its place.
func planBitbucketResume(ctx context.Context, org *organization.Organization, group *repo_model.RepoGroup, cursor *repo_model.BitbucketImportCursor, ritem *BitbucketImportItem) (string, error) {
	if cursor.RepoID != 0 {
		repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, cursor.RepoID)
		if repo_model.IsErrRepoNotExist(err) {
			return "", nil // deleted: start over
		} else if err != nil {
			return "", err
		}
		if repo.IsTrashed() || repo.OwnerID != org.ID || group == nil || repo.GroupID != group.ID || repo.LowerName != strings.ToLower(ritem.slug) {
			return "partly imported, but since trashed, moved, renamed or transferred", nil
		}
		ritem.repo, ritem.cursor = repo, cursor
		return "", nil
	}
	if group == nil {
		return "", nil
	}
	repo, err := repo_model.GetRepositoryByPath(ctx, org.ID, group.Name, ritem.slug)
	if repo_model.IsErrRepoNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if repo.Status != repo_model.RepositoryBeingMigrated || repo.OriginalServiceType != structs.BitbucketDataCenterService || repo.OriginalURL != ritem.OldWeb {
		return "", nil // someone else's: the name check reports it
	}
	if origin, err := repo_model.GetBitbucketOrigin(ctx, repo.ID); err != nil || origin != nil {
		return "", err
	}
	// a migration task's repository is the task's, also when it migrates the same Bitbucket repository
	if _, err := admin_model.GetMigratingTask(ctx, repo.ID); !admin_model.IsErrTaskDoesNotExist(err) {
		return "", err
	}
	ritem.repo, ritem.cursor = repo, cursor
	return "", nil
}

// importBitbucketRepository imports one planned or resumed repository, phase by phase, and moves its cursor along.
// A failure before the git data is in deletes the repository, so the next run starts it over; a later one keeps it,
// and the next run resumes it.
func importBitbucketRepository(ctx context.Context, doer *user_model.User, org *organization.Organization, d *BitbucketDataCenterDownloader, report *BitbucketImportReport, group *repo_model.RepoGroup, ritem *BitbucketImportItem, opts BitbucketImportOptions, failure func(*BitbucketImportItem, error)) {
	server := d.baseURL.String()
	key, slug := strings.ToUpper(ritem.key), strings.ToLower(ritem.slug)
	cursor, repo, resumed := ritem.cursor, ritem.repo, ""
	var err error
	if cursor == nil {
		if cursor, err = repo_model.StartBitbucketImportCursor(ctx, server, key, slug); err != nil {
			failure(ritem, err)
			return
		}
	} else {
		resumed = describeBitbucketCursor(cursor)
	}
	// purge deletes a repository whose git data failed, so a rerun imports it. It runs even when ctx was cancelled (a
	// Ctrl-C or a dropped CLI connection), which also kills the clone.
	purge := func(repo *repo_model.Repository, err error) {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if derr := repo_service.DeleteRepositoryPermanently(pctx, doer, repo, false); derr != nil {
			err = fmt.Errorf("%w; deleting the half-imported repository failed too: delete %s and rerun", err, repo.FullName())
		}
		failure(ritem, err)
	}
	if repo == nil {
		// create the repository first, as the migration task does, so a failed one can be deleted by its ID
		repo, err = repo_service.CreateRepositoryDirectly(ctx, doer, org.AsUser(), repo_service.CreateRepoOptions{
			Name:           ritem.slug,
			GroupID:        group.ID,
			OriginalURL:    ritem.OldWeb,
			GitServiceType: structs.BitbucketDataCenterService,
			IsPrivate:      true,
			Status:         repo_model.RepositoryBeingMigrated,
		})
		if err != nil {
			if cursor.RepoID == 0 { // names no repository: nothing to resume
				if derr := repo_model.DeleteBitbucketImportCursor(context.WithoutCancel(ctx), cursor.ID); derr != nil {
					err = fmt.Errorf("%w; deleting its import cursor failed too: %w", err, derr)
				}
			}
			failure(ritem, err)
			return
		}
	}
	if cursor.RepoID != repo.ID {
		cursor.RepoID = repo.ID
		if err := repo_model.UpdateBitbucketImportCursor(context.WithoutCancel(ctx), cursor); err != nil {
			purge(repo, err)
			return
		}
	}

	resume := &bitbucketResume{ctx: context.WithoutCancel(ctx), cursor: cursor}
	notes := &bitbucketNotes{}
	rctx := withBitbucketRecord(withBitbucketResume(withBitbucketNotes(ctx, notes), resume))
	migrateOpts := base.MigrateOptions{
		CloneAddr:       ritem.OldHTTP,
		OriginalURL:     ritem.OldWeb,
		AuthToken:       opts.Token,
		RepoName:        ritem.slug,
		MigrateToRepoID: repo.ID,
		Private:         true,
		GitServiceType:  structs.BitbucketDataCenterService,
		PullRequests:    opts.PullRequests,
		Comments:        opts.PullRequests,
	}
	// a repository that is no longer being migrated got past the migration's last step: its pull requests are in
	if repo.Status == repo_model.RepositoryBeingMigrated {
		if cursor.Phase == repo_model.BitbucketPhaseGit {
			_, err = MigrateRepository(rctx, doer, org.Name, migrateOpts, resume.messenger)
		} else if err = deleteBitbucketPartialPullRequests(ctx, doer, repo, cursor.PullRequest); err == nil {
			err = resumePullRequests(rctx, doer, repo, migrateOpts, resume.messenger)
		}
		if err == nil {
			err = resume.err
		}
		if err != nil && cursor.Phase == repo_model.BitbucketPhaseGit {
			purge(repo, err)
			return
		} else if err != nil {
			failure(ritem, fmt.Errorf("%w; run the import again to resume it", err))
			return
		}
	}
	if cursor.Phase != repo_model.BitbucketPhaseStatuses {
		cursor.Phase = repo_model.BitbucketPhaseStatuses
		if err := repo_model.UpdateBitbucketImportCursor(context.WithoutCancel(ctx), cursor); err != nil {
			failure(ritem, fmt.Errorf("%w; run the import again to resume it", err))
			return
		}
	}
	migrated, err := repo_model.GetRepositoryByID(ctx, repo.ID)
	if err != nil {
		failure(ritem, fmt.Errorf("%w; run the import again to resume it", err))
		return
	}
	ritem.repo = migrated
	ritem.NewHTTP, ritem.NewSSH, ritem.NewWeb = migrated.CloneLink().HTTPS, migrated.CloneLink().SSH, migrated.HTMLURL()
	addBitbucketPRNotes(report, ritem, notes)
	if item := importBitbucketBuildStatuses(ctx, d, doer, migrated, ritem); item != nil {
		report.Items = append(report.Items, item)
		ritem.unclean = item.Status == BitbucketFailed
	}
	if ctx.Err() != nil {
		ritem.set(BitbucketFailed, "the import was cancelled during the build statuses; run it again to resume it")
		return
	}
	importBitbucketDevSensei(ctx, doer, migrated, ritem, report)
	recordBitbucketRefs(ctx, migrated)
	if err := repo_model.FinishBitbucketImport(ctx, cursor); err != nil {
		failure(ritem, fmt.Errorf("recording the origin failed: %w; run the import again to resume it", err))
		return
	}
	ritem.set(BitbucketCreated, resumed)
}

// deleteBitbucketPartialPullRequests deletes the pull requests of a repository being migrated after the last batch
// that was stored whole, so the resumed import creates them again with all their comments and reviews. The repository
// isn't usable before the migration ends, so nothing else wrote them.
func deleteBitbucketPartialPullRequests(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, after int64) error {
	var partial []*issues_model.Issue
	if err := db.GetEngine(ctx).Where("repo_id = ? AND `index` > ?", repo.ID, after).OrderBy("`index`").Find(&partial); err != nil {
		return err
	}
	if len(partial) == 0 {
		return nil
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, repo)
	if err != nil {
		return err
	}
	defer gitRepo.Close()
	for _, issue := range partial {
		issue.Repo = repo
		if err := issue_service.DeleteIssue(ctx, doer, gitRepo, issue); err != nil {
			return fmt.Errorf("deleting the partly imported pull request #%d: %w", issue.Index, err)
		}
		if err := repo_model.DeleteBitbucketImportedOfIssue(ctx, issue.ID); err != nil {
			return err
		}
	}
	return nil
}
