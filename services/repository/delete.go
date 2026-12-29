// Copyright 2023 The Gitea Authors. All rights reserved.
// Copyright 2024 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"database/sql"
	"fmt"

	"forgejo.org/models"
	actions_model "forgejo.org/models/actions"
	activities_model "forgejo.org/models/activities"
	admin_model "forgejo.org/models/admin"
	asymkey_model "forgejo.org/models/asymkey"
	auth_model "forgejo.org/models/auth"
	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	packages_model "forgejo.org/models/packages"
	access_model "forgejo.org/models/perm/access"
	project_model "forgejo.org/models/project"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	secretscan_model "forgejo.org/models/secretscan"
	system_model "forgejo.org/models/system"
	user_model "forgejo.org/models/user"
	vulnerability_model "forgejo.org/models/vulnerability"
	"forgejo.org/models/webhook"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/git"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/lfs"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	actions_service "forgejo.org/services/actions"
	federation_service "forgejo.org/services/federation"

	"xorm.io/builder"
)

type DeleteRepositoryOpts struct {
	// Don't modify teams if they are attached to this repository.
	IgnoreOrgTeams bool
	// Keep migration-related beans. Should only be used to cleanup data to
	// start another migration.
	KeepMigrationBeans bool
}

// DeleteRepository deletes a repository for a user or organization.
// make sure if you call this func to close open sessions (sqlite will otherwise get a deadlock)
func DeleteRepositoryDirectly(ctx context.Context, repoID int64, opts DeleteRepositoryOpts) error {
	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, repoID)
	if err != nil {
		return err
	}

	// Query the action tasks of this repo, they will be needed after they have been deleted to remove the logs
	tasks, err := db.Find[actions_model.ActionTask](ctx, actions_model.FindTaskOptions{RepoID: repoID})
	if err != nil {
		return fmt.Errorf("find actions tasks of repo %v: %w", repoID, err)
	}

	// Query the artifacts of this repo, they will be needed after they have been deleted to remove artifacts files in ObjectStorage
	artifacts, err := db.Find[actions_model.ActionArtifact](ctx, actions_model.FindArtifactsOptions{RepoID: repoID})
	if err != nil {
		return fmt.Errorf("list actions artifacts of repo %v: %w", repoID, err)
	}

	var needRewriteKeysFile bool
	var attachmentPaths []string
	var archivePaths []string
	var lfsPaths []string
	var releaseAttachments []string
	var newAttachmentPaths []string

	if err := db.WithTxOpts(ctx, &db.TransactionConfig{
		// This transaction is gigantic, and of all transactions touches the most
		// tables, not only to read from them but also to delete many rows from
		// them. As such, we don't want to this transaction to lock rows and block
		// other queries from completing. This locking behavior is problematic for
		// large (public) instances, where deletion of large repositories will
		// happen periodically and can practically halt the instance on a numerous
		// of update/insert operations.
		//
		// This locking behavior is not observed when the isolation level is in
		// READ COMMITED. There's a risk with this isolation level, that between the
		// deletion query of some table and the COMMIT query that there's a window
		// for orphaned records to come into existence. Orphaned records, most can
		// be caught on a routinely basis by running the check-db-consistency doctor
		// command.
		IsolationLevel: sql.LevelReadCommitted,
	}, func(ctx context.Context) error {
		sess := db.GetEngine(ctx)

		// lock the repository row first: a secret scan that stores its result takes the same lock before it writes,
		// so it either finishes before the rows below are deleted or finds no repository (no orphan rows)
		if _, err := db.Exec(ctx, "UPDATE `repository` SET id = id WHERE id = ?", repoID); err != nil {
			return fmt.Errorf("lock repository: %w", err)
		}

		counts, err := deleteCounts(ctx, repo.ID)
		if err != nil {
			return err
		}
		if err := repo_model.RecordRepo(ctx, "repo.repository.deleted", repo, map[string]any{
			"counts": counts, "purge": repo.TrashedUnix != 0, // deleting it from the trash purges it
		}); err != nil {
			return err
		}

		// In case owner is a organization, we have to change repo specific teams
		// if ignoreOrgTeams is not true
		// (a trashed repository can have an owner in the trash)
		var org *user_model.User
		if !opts.IgnoreOrgTeams {
			if org, err = user_model.GetUserByIDIncludingTrashed(ctx, repo.OwnerID); err != nil {
				return err
			}
		}

		// Delete Deploy Keys
		deployKeys, err := db.Find[asymkey_model.DeployKey](ctx, asymkey_model.ListDeployKeysOptions{RepoID: repoID})
		if err != nil {
			return fmt.Errorf("listDeployKeys: %w", err)
		}
		needRewriteKeysFile = len(deployKeys) > 0
		for _, dKey := range deployKeys {
			if err := models.DeleteDeployKey(ctx, dKey.ID, repoID); err != nil {
				return fmt.Errorf("deleteDeployKeys: %w", err)
			}
		}

		// If the repository was reported as abusive, a shadow copy should be created before deletion.
		if err := repo_model.IfNeededCreateShadowCopyForRepository(ctx, repo, false); err != nil {
			return err
		}

		if org != nil && org.IsOrganization() {
			teams, err := organization.FindOrgTeams(ctx, org.ID)
			if err != nil {
				return err
			}
			for _, t := range teams {
				if !organization.HasTeamRepo(ctx, t.OrgID, t.ID, repoID) {
					continue
				} else if err = removeRepositoryFromTeam(ctx, t, repo, false); err != nil {
					return err
				}
			}
		}

		attachments := make([]*repo_model.Attachment, 0, 20)
		if err = sess.Join("INNER", "`release`", "`release`.id = `attachment`.release_id").
			Where("`release`.repo_id = ?", repoID).
			Find(&attachments); err != nil {
			return err
		}
		releaseAttachments = make([]string, 0, len(attachments))
		for i := 0; i < len(attachments); i++ {
			releaseAttachments = append(releaseAttachments, attachments[i].RelativePath())
		}

		if _, err := db.Exec(ctx, "UPDATE `user` SET num_stars=num_stars-1 WHERE id IN (SELECT `uid` FROM `star` WHERE repo_id = ?)", repo.ID); err != nil {
			return err
		}

		if setting.Database.Type.IsMySQL() {
			// mariadb:10 does not use the hook_task KEY when using IN.
			// https://codeberg.org/forgejo/forgejo/issues/3678
			//
			// Version 11 does support it, but is not available in debian yet.
			// Version 11.4 LTS is not available yet (stable should be released mid 2024 https://mariadb.org/mariadb/all-releases/)

			// Sqlite does not support the DELETE *** FROM *** syntax
			// https://stackoverflow.com/q/24511153/3207406

			// in the meantime, use a dedicated query for mysql...
			if _, err := db.Exec(ctx, "DELETE `hook_task` FROM `hook_task` INNER JOIN `webhook` ON `webhook`.id = `hook_task`.hook_id WHERE `webhook`.repo_id = ?", repo.ID); err != nil {
				return err
			}
		} else {
			if _, err := db.GetEngine(ctx).In("hook_id", builder.Select("id").From("webhook").Where(builder.Eq{"webhook.repo_id": repo.ID})).
				Delete(&webhook.HookTask{}); err != nil {
				return err
			}
		}

		// CleanupEphemeralRunnersByPickedTaskOfRepo deletes ephemeral global/org/user that have started any task of this repo, as they cannot pick a second task
		// This method will delete affected ephemeral global/org/user runners
		// &actions_model.ActionRunner{RepoID: repoID} does only handle ephemeral repository runners
		if err := actions_service.CleanupEphemeralRunnersByPickedTaskOfRepo(ctx, repoID); err != nil {
			return fmt.Errorf("cleanupEphemeralRunners: %w", err)
		}

		if _, err := db.GetEngine(ctx).In("environment_id", builder.Select("id").From("action_environment").Where(builder.Eq{"repo_id": repoID})).
			Delete(new(actions_model.ActionEnvironmentReviewer)); err != nil {
			return fmt.Errorf("delete the reviewers of the environments: %w", err)
		}
		if _, _, err := actions_model.DeleteEnvironmentAdditions(ctx, builder.Eq{"repo_id": repoID}); err != nil {
			return fmt.Errorf("delete the additions to inherited environments: %w", err)
		}

		if err := db.DeleteBeans(ctx,
			&access_model.Access{RepoID: repo.ID},
			&asymkey_model.OrgDeployKeyRepo{RepoID: repoID},
			&actions_model.ActionEnvironmentRepo{RepoID: repoID},
			&activities_model.Action{RepoID: repo.ID},
			&repo_model.BranchCleanupState{RepoID: repoID},
			&repo_model.Collaboration{RepoID: repoID},
			&issues_model.Comment{RefRepoID: repoID},
			&git_model.CommitStatus{RepoID: repoID},
			&git_model.Branch{RepoID: repoID},
			&git_model.LFSLock{RepoID: repoID},
			&repo_model.LanguageStat{RepoID: repoID},
			&issues_model.Milestone{RepoID: repoID},
			&repo_model.Mirror{RepoID: repoID},
			&activities_model.Notification{RepoID: repoID},
			&git_model.ProtectedBranch{RepoID: repoID},
			&git_model.ProtectedBranchRepo{RepoID: repoID},
			&git_model.ProtectedTag{RepoID: repoID},
			&git_model.BranchPusher{RepoID: repoID},
			&git_model.PushRule{RepoID: repoID},
			&repo_model.PushMirror{RepoID: repoID},
			&repo_model.Release{RepoID: repoID},
			// (the code indexer rows stay: the code indexer deletes them once the documents are gone)
			&repo_model.RepoIndexerStatus{RepoID: repoID, IndexerType: repo_model.RepoIndexerTypeStats},
			&repo_model.Redirect{RedirectRepoID: repoID},
			&repo_model.Star{RepoID: repoID},
			&repo_model.BitbucketOrigin{RepoID: repoID},
			&repo_model.BitbucketImportCursor{RepoID: repoID},
			&repo_model.BitbucketImported{RepoID: repoID},
			&repo_model.BitbucketRef{RepoID: repoID},
			&repo_model.Watch{RepoID: repoID},
			&issues_model.ReviewLabel{RepoID: repoID},
			&user_model.NotificationSetting{RepoID: repoID},
			&webhook.Webhook{RepoID: repoID},
			&secret_model.Secret{RepoID: repoID},
			&secret_model.ReferenceGrant{RepoID: repoID},
			&secret_model.ReferenceTick{RepoID: repoID},
			&actions_model.ActionSecureFile{RepoID: repoID},
			&actions_model.ActionTaskStepSummary{RepoID: repoID},
			&actions_model.ActionTestCase{RepoID: repoID},
			&actions_model.ActionTestReport{RepoID: repoID},
			&actions_model.ActionTaskStep{RepoID: repoID},
			&actions_model.ActionTask{RepoID: repoID},
			&actions_model.ActionRunJob{RepoID: repoID},
			&actions_model.ActionRun{RepoID: repoID},
			&actions_model.ActionRunner{RepoID: repoID},
			&actions_model.ActionVariable{RepoID: repoID},
			&actions_model.ActionEnvironment{RepoID: repoID},
			&actions_model.ActionDeployment{RepoID: repoID},
			&actions_model.ActionScheduledDispatch{RepoID: repoID},
			&actions_model.ActionScheduleSpec{RepoID: repoID},
			&actions_model.ActionSchedule{RepoID: repoID},
			&actions_model.ActionArtifact{RepoID: repoID},
			&actions_model.ActionUser{RepoID: repoID},
			&repo_model.RepoArchiveDownloadCount{RepoID: repoID},
			&repo_model.Dependency{RepoID: repoID},
			&repo_model.DependencyScan{RepoID: repoID},
			&vulnerability_model.Alert{RepoID: repoID},
			&secretscan_model.Scan{RepoID: repoID},
			&secretscan_model.Alert{RepoID: repoID},
			&secretscan_model.Location{RepoID: repoID},
			&codescan_model.Analysis{RepoID: repoID},
			&codescan_model.Alert{RepoID: repoID},
			&codescan_model.Instance{RepoID: repoID},
			&actions_model.ActionRunnerToken{RepoID: optional.Some(repoID)},
			&auth_model.AccessTokenResourceRepo{RepoID: repoID},
		); err != nil {
			return fmt.Errorf("deleteBeans: %w", err)
		}
		if err := auth_model.DeleteOwnedAccessTokens(ctx, auth_model.AccessTokenOwnerRepo, repoID, 0); err != nil {
			return fmt.Errorf("DeleteOwnedAccessTokens: %w", err)
		}

		if !opts.KeepMigrationBeans {
			if err := db.DeleteBeans(ctx,
				&admin_model.Task{RepoID: repoID},
				&repo_model.RepoUnit{RepoID: repoID},
			); err != nil {
				return fmt.Errorf("deleteBeans: %w", err)
			}
		}

		// Delete Pulls and related objects
		if err := issues_model.DeletePullsByBaseRepoID(ctx, repoID); err != nil {
			return err
		}

		if !opts.KeepMigrationBeans {
			if cnt, err := sess.ID(repoID).Delete(&repo_model.Repository{}); err != nil {
				return err
			} else if cnt != 1 {
				return repo_model.ErrRepoNotExist{
					ID:        repoID,
					OwnerName: "",
					Name:      "",
				}
			}
			if err := repo_model.ReleaseRepoName(ctx, repo); err != nil {
				return err
			}
		}

		// Delete Labels and related objects
		if err := issues_model.DeleteLabelsByRepoID(ctx, repoID); err != nil {
			return err
		}

		// Delete Issues and related objects
		if attachmentPaths, err = issues_model.DeleteIssuesByRepoID(ctx, repoID); err != nil {
			return err
		}

		// Delete issue index
		if err := db.DeleteResourceIndex(ctx, "issue_index", repoID); err != nil {
			return err
		}
		if err := db.DeleteResourceIndex(ctx, "secret_scanning_alert_index", repoID); err != nil {
			return err
		}
		if err := db.DeleteResourceIndex(ctx, "code_scanning_alert_index", repoID); err != nil {
			return err
		}

		if repo.IsFork {
			if _, err := db.Exec(ctx, "UPDATE `repository` SET num_forks=num_forks-1 WHERE id=?", repo.ForkID); err != nil {
				return fmt.Errorf("decrease fork count: %w", err)
			}
		}

		// a trashed repository was already taken off the owner's count when it was trashed
		if !repo.IsTrashed() {
			if _, err := db.Exec(ctx, "UPDATE `user` SET num_repos=num_repos-1 WHERE id=?", repo.OwnerID); err != nil {
				return err
			}
		}

		if len(repo.Topics) > 0 {
			if err := repo_model.RemoveTopicsFromRepo(ctx, repo.ID); err != nil {
				return err
			}
		}

		if err := project_model.DeleteProjectByRepoID(ctx, repoID); err != nil {
			return fmt.Errorf("unable to delete projects for repo[%d]: %w", repoID, err)
		}

		// Remove LFS objects
		var lfsObjects []*git_model.LFSMetaObject
		if err = sess.Where("repository_id=?", repoID).Find(&lfsObjects); err != nil {
			return err
		}

		lfsPaths = make([]string, 0, len(lfsObjects))
		for _, v := range lfsObjects {
			count, err := db.CountByBean(ctx, &git_model.LFSMetaObject{Pointer: lfs.Pointer{Oid: v.Oid}})
			if err != nil {
				return err
			}
			if count > 1 {
				continue
			}

			lfsPaths = append(lfsPaths, v.RelativePath())
		}

		if _, err := db.DeleteByBean(ctx, &git_model.LFSMetaObject{RepositoryID: repoID}); err != nil {
			return err
		}

		// Remove archives
		var archives []*repo_model.RepoArchiver
		if err = sess.Where("repo_id=?", repoID).Find(&archives); err != nil {
			return err
		}

		archivePaths = make([]string, 0, len(archives))
		for _, v := range archives {
			archivePaths = append(archivePaths, v.RelativePath())
		}

		if _, err := db.DeleteByBean(ctx, &repo_model.RepoArchiver{RepoID: repoID}); err != nil {
			return err
		}

		if repo.NumForks > 0 {
			if _, err = sess.Exec("UPDATE `repository` SET fork_id=0,is_fork=? WHERE fork_id=?", false, repo.ID); err != nil {
				log.Error("reset 'fork_id' and 'is_fork': %v", err)
			}
		}

		// Get all attachments with both issue_id and release_id are zero
		var newAttachments []*repo_model.Attachment
		if err := sess.Where(builder.Eq{
			"repo_id":    repo.ID,
			"issue_id":   0,
			"release_id": 0,
		}).Find(&newAttachments); err != nil {
			return err
		}

		newAttachmentPaths = make([]string, 0, len(newAttachments))
		for _, attach := range newAttachments {
			newAttachmentPaths = append(newAttachmentPaths, attach.RelativePath())
		}

		if _, err := sess.Where("repo_id=?", repo.ID).Delete(new(repo_model.Attachment)); err != nil {
			return err
		}

		if err := federation_service.DeleteFollowingRepos(ctx, repo.ID); err != nil {
			return err
		}

		// unlink packages linked to this repository
		return packages_model.UnlinkRepositoryFromAllPackages(ctx, repoID)
	}); err != nil {
		return err
	}
	if setting.Indexer.RepoIndexerEnabled {
		// once the row is gone for good (the notifier queues the repository before), so that the code indexer
		// drops its documents; a crash before that leaves the ledger row for code_indexer.PurgeOrphans
		db.AfterTx(ctx, func() { code_indexer.UpdateRepoIndexer(repo) })
	}

	if needRewriteKeysFile {
		if err := asymkey_model.RewriteAllPublicKeys(ctx); err != nil {
			log.Error("RewriteAllPublicKeys failed: %v", err)
		}
	}

	// We should always delete the files after the database transaction succeed. If
	// we delete the file but the database rollback, the repository will be broken.

	// Remove repository files.
	repoPath := repo.RepoPath()
	system_model.RemoveAllWithNotice(ctx, "Delete repository files", repoPath)
	git.PurgePackCache(repo.ID)

	// Remove wiki files
	if repo.HasWiki() {
		system_model.RemoveAllWithNotice(ctx, "Delete repository wiki", repo.WikiPath())
	}

	// Remove archives
	for _, archive := range archivePaths {
		system_model.RemoveStorageWithNotice(ctx, storage.RepoArchives, "Delete repo archive file", archive)
	}

	// Remove lfs objects
	for _, lfsObj := range lfsPaths {
		system_model.RemoveStorageWithNotice(ctx, storage.LFS, "Delete orphaned LFS file", lfsObj)
	}

	// Remove issue attachment files.
	for _, attachment := range attachmentPaths {
		system_model.RemoveStorageWithNotice(ctx, storage.Attachments, "Delete issue attachment", attachment)
	}

	// Remove release attachment files.
	for _, releaseAttachment := range releaseAttachments {
		system_model.RemoveStorageWithNotice(ctx, storage.Attachments, "Delete release attachment", releaseAttachment)
	}

	// Remove attachment with no issue_id and release_id.
	for _, newAttachment := range newAttachmentPaths {
		system_model.RemoveStorageWithNotice(ctx, storage.Attachments, "Delete issue attachment", newAttachment)
	}

	if len(repo.Avatar) > 0 {
		if err := storage.RepoAvatars.Delete(repo.CustomAvatarRelativePath()); err != nil {
			return fmt.Errorf("Failed to remove %s: %w", repo.Avatar, err)
		}
	}

	// Finally, delete action logs after the actions have already been deleted to avoid new log files
	for _, task := range tasks {
		if !task.HasLogs() {
			continue
		}

		err := actions_module.RemoveLogs(ctx, task.LogInStorage, task.LogFilename)
		if err != nil {
			log.Error("remove log file %q: %v", task.LogFilename, err)
			// go on
		}
	}

	// delete actions artifacts in ObjectStorage after the repo have already been deleted
	for _, art := range artifacts {
		if err := storage.ActionsArtifacts.Delete(art.StoragePath); err != nil {
			log.Error("remove artifact file %q: %v", art.StoragePath, err)
			// go on
		}
	}

	return nil
}

// removeRepositoryFromTeam removes a repository from a team and recalculates access
// Note: Repository shall not be removed from team if it includes all repositories (unless the repository is deleted)
func removeRepositoryFromTeam(ctx context.Context, t *organization.Team, repo *repo_model.Repository, recalculate bool) (err error) {
	e := db.GetEngine(ctx)
	if err = organization.RemoveTeamRepo(ctx, t.ID, repo.ID); err != nil {
		return err
	}

	// a trashed repository was already taken off the team's count when it was trashed
	if !repo.IsTrashed() {
		t.NumRepos--
		if _, err = e.ID(t.ID).Cols("num_repos").Update(t); err != nil {
			return err
		}
	}

	// Don't need to recalculate when delete a repository from organization.
	if recalculate {
		if err = access_model.RecalculateTeamAccesses(ctx, repo, t.ID); err != nil {
			return err
		}
	}

	teamUsers, err := organization.GetTeamUsersByTeamID(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("getTeamUsersByTeamID: %w", err)
	}
	for _, teamUser := range teamUsers {
		has, err := access_model.HasAccess(ctx, teamUser.UID, repo)
		if err != nil {
			return err
		} else if has {
			continue
		}

		if err = repo_model.WatchRepoExplicitly(ctx, teamUser.UID, repo.ID, repo_model.WatchNoneSelection); err != nil {
			return err
		}

		// Remove all IssueWatches a user has subscribed to in the repositories
		if err := issues_model.RemoveIssueWatchersByRepoID(ctx, teamUser.UID, repo.ID); err != nil {
			return err
		}
	}

	return nil
}

// HasRepository returns true if given repository belong to team.
func HasRepository(ctx context.Context, t *organization.Team, repoID int64) bool {
	return organization.HasTeamRepo(ctx, t.OrgID, t.ID, repoID)
}

// RemoveRepositoryFromTeam removes repository from team of organization.
// If the team shall include all repositories the request is ignored.
func RemoveRepositoryFromTeam(ctx context.Context, t *organization.Team, repoID int64) error {
	if !HasRepository(ctx, t, repoID) {
		return nil
	}

	if t.IncludesAllRepositories {
		return nil
	}

	repo, err := repo_model.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return err
	}

	ctx, committer, err := db.TxContext(ctx)
	if err != nil {
		return err
	}
	defer committer.Close()

	// the lock order of link, unlink and move: the project row, the repository row, then the team row; a move
	// meanwhile fails this
	if repo.GroupID != 0 {
		if _, err := repo_model.LockRepoGroup(ctx, repo.OwnerID, repo.GroupID); err != nil {
			return err
		}
	}
	if _, err := db.Exec(ctx, "UPDATE `repository` SET group_id = group_id WHERE id = ?", repo.ID); err != nil {
		return err
	}
	if has, err := db.GetEngine(ctx).Table("repository").Where("id = ? AND group_id = ?", repo.ID, repo.GroupID).Exist(); err != nil {
		return err
	} else if !has {
		return ErrRepoMoved
	}
	if _, err := db.Exec(ctx, "UPDATE `team` SET org_id = org_id WHERE id = ?", t.ID); err != nil {
		return err
	}
	if !HasRepository(ctx, t, repoID) {
		return nil
	}

	// a repository the team has through a linked project stays, as a ViaGroup row
	if repo.GroupID != 0 {
		if linked, err := db.GetEngine(ctx).Exist(&organization.TeamGroup{TeamID: t.ID, GroupID: repo.GroupID}); err != nil {
			return err
		} else if linked {
			if _, err := db.GetEngine(ctx).Where("team_id = ? AND repo_id = ?", t.ID, repo.ID).Cols("via_group").Update(&organization.TeamRepo{ViaGroup: true}); err != nil {
				return err
			}
			return committer.Commit()
		}
	}

	if err = removeRepositoryFromTeam(ctx, t, repo, true); err != nil {
		return err
	}
	if err := organization.RecordTeamRepo(ctx, "org.team.repo_removed", t, repo); err != nil {
		return err
	}

	return committer.Commit()
}

// DeleteOwnerRepositoriesDirectly calls DeleteRepositoryDirectly for all repos of the given owner
func DeleteOwnerRepositoriesDirectly(ctx context.Context, owner *user_model.User) error {
	for {
		repos, _, err := repo_model.GetUserRepositories(ctx, &repo_model.SearchRepoOptions{
			ListOptions: db.ListOptions{
				PageSize: repo_model.RepositoryListDefaultPageSize,
				Page:     1,
			},
			Private:        true,
			IncludeTrashed: true,
			OwnerID:        owner.ID,
			Actor:          owner,
		})
		if err != nil {
			return fmt.Errorf("GetUserRepositories: %w", err)
		}
		if len(repos) == 0 {
			break
		}
		for _, repo := range repos {
			if err := DeleteRepositoryDirectly(ctx, repo.ID, DeleteRepositoryOpts{}); err != nil {
				return fmt.Errorf("unable to delete repository %s for %s[%d]. Error: %w", repo.Name, owner.Name, owner.ID, err)
			}
		}
	}
	return nil
}

// deleteCounts counts the rows deleting the repository repoID removes with it, for its audit entry.
func deleteCounts(ctx context.Context, repoID int64) (map[string]int64, error) {
	counts := map[string]int64{}
	for _, c := range []struct {
		name, table string
		cond        builder.Cond
	}{
		{"collaborators", "collaboration", builder.Eq{"repo_id": repoID}},
		{"teams", "team_repo", builder.Eq{"repo_id": repoID}},
		{"deploy_keys", "deploy_key", builder.Eq{"repo_id": repoID}},
		{"deploy_key_selections", "org_deploy_key_repo", builder.Eq{"repo_id": repoID}},
		{"environment_selections", "action_environment_repo", builder.Eq{"repo_id": repoID}},
		{"runners", "action_runner", builder.Eq{"repo_id": repoID}.And(builder.IsNull{"deleted"}.Or(builder.Eq{"deleted": 0}))},
		{"runner_tokens", "action_runner_token", builder.Eq{"repo_id": repoID}},
		{"token_selections", "access_token_resource_repo", builder.Eq{"repo_id": repoID}},
		{"access_tokens", "access_token", builder.Eq{"owner_type": auth_model.AccessTokenOwnerRepo, "owner_id": repoID}},
		{"secrets", "secret", builder.Eq{"repo_id": repoID}},
		{"secret_reference_grants", "secret_reference_grant", builder.Eq{"repo_id": repoID}},
		{"variables", "action_variable", builder.Eq{"repo_id": repoID}},
		{"environments", "action_environment", builder.Eq{"repo_id": repoID}},
		{"deployments", "action_deployment", builder.Eq{"repo_id": repoID}},
		{"webhooks", "webhook", builder.Eq{"repo_id": repoID}},
		{"branch_rules", "protected_branch", builder.Eq{"repo_id": repoID}},
	} {
		n, err := db.GetEngine(ctx).Table(c.table).Where(c.cond).Count()
		if err != nil {
			return nil, err
		}
		counts[c.name] = n
	}
	return counts, nil
}
