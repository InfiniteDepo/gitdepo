// Copyright 2019 The Gitea Authors. All rights reserved.
// Copyright 2024 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"forgejo.org/models"
	activities_model "forgejo.org/models/activities"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/models/webhook"
	issue_indexer "forgejo.org/modules/indexer/issues"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
)

// CreateRepositoryByExample creates a repository for the user/organization.
func CreateRepositoryByExample(ctx context.Context, doer, u *user_model.User, repo *repo_model.Repository, overwriteOrAdopt, isFork bool) (err error) {
	if u.IsArchived {
		return organization.ErrOrgArchived{Name: u.Name}
	}
	if err = CheckPersonalRepoPolicy(ctx, doer, u, repo.IsPrivate); err != nil {
		return err
	}
	if err = CheckPersonalRepoLimit(ctx, u); err != nil {
		return err
	}
	if err = repo_model.IsUsableRepoName(repo.Name); err != nil {
		return err
	}

	// the group name is taken from the owner's group, never from the caller
	repo.GroupName = ""
	if repo.GroupID != 0 {
		group, err := repo_model.LockRepoGroup(ctx, u.ID, repo.GroupID) // until the teams linked to it are added
		if err != nil {
			return err
		}
		repo.GroupName = group.Name
	}

	has, err := repo_model.IsRepositoryModelExistInGroup(ctx, u.ID, repo.GroupID, repo.Name)
	if err != nil {
		return fmt.Errorf("IsRepositoryExist: %w", err)
	} else if has {
		return repo_model.ErrRepoAlreadyExist{
			Uname: u.Name,
			Name:  repo.Name,
		}
	}

	if err = repo_model.ClaimRepoName(ctx, repo); err != nil {
		return err
	}
	if err = repo_model.TakeRedirectPath(ctx, u, repo.GroupID, repo.Name, 0); err != nil {
		return err
	}
	repo.StorageShare, repo.StorageFolder = "", "" // never the caller's: assigned once the ID is known
	if err = db.Insert(ctx, repo); err != nil {
		return err
	}
	// an adopted repository stays where its files are
	if err = repo_model.AssignStorageLocation(ctx, u, repo, overwriteOrAdopt); err != nil {
		return err
	}
	repoPath := repo.RepoPath()
	isExist, err := util.IsExist(repoPath)
	if err != nil {
		log.Error("Unable to check if %s exists. Error: %v", repoPath, err)
		return err
	}
	if !overwriteOrAdopt && isExist {
		log.Error("Files already exist in %s and we are not going to adopt or delete.", repoPath)
		return repo_model.ErrRepoFilesAlreadyExist{
			Uname: u.Name,
			Name:  repo.Name,
		}
	}

	// insert units for repo
	defaultUnits := unit.DefaultRepoUnits
	switch {
	case isFork:
		defaultUnits = unit.DefaultForkRepoUnits
	case repo.IsMirror:
		defaultUnits = unit.DefaultMirrorRepoUnits
	case len(setting.Repository.DefaultRepoUnits) == 0:
		// app.ini DEFAULT_REPO_UNITS wins over the list site admins set
		if keys := setting.Config().RepoUnitPolicy.Value(ctx).DefaultUnits; keys != nil {
			defaultUnits, _ = unit.FindUnitTypes(keys...)
		}
	}
	hidden := repo_model.HiddenUnits(ctx, u)
	units := make([]repo_model.RepoUnit, 0, len(defaultUnits))
	for _, tp := range defaultUnits {
		if hidden.Contains(tp) || tp.UnitGlobalDisabled() || !tp.CanBeDefault() {
			continue
		}
		switch tp {
		case unit.TypeIssues:
			units = append(units, repo_model.RepoUnit{
				RepoID: repo.ID,
				Type:   tp,
				Config: &repo_model.IssuesConfig{
					EnableTimetracker:                setting.Service.DefaultEnableTimetracking,
					AllowOnlyContributorsToTrackTime: setting.Service.DefaultAllowOnlyContributorsToTrackTime,
					EnableDependencies:               setting.Service.DefaultEnableDependencies,
				},
			})
		case unit.TypePullRequests:
			units = append(units, repo_model.RepoUnit{
				RepoID: repo.ID,
				Type:   tp,
				Config: &repo_model.PullRequestsConfig{
					AllowMerge: true, AllowRebase: true, AllowRebaseMerge: true, AllowSquash: true, AllowFastForwardOnly: true,
					DefaultMergeStyle:          repo_model.MergeStyle(setting.Repository.PullRequest.DefaultMergeStyle),
					DefaultUpdateStyle:         repo_model.UpdateStyle(setting.Repository.PullRequest.DefaultUpdateStyle),
					AllowRebaseUpdate:          true,
					DefaultAllowMaintainerEdit: true,
				},
			})
		default:
			units = append(units, repo_model.RepoUnit{
				RepoID: repo.ID,
				Type:   tp,
			})
		}
	}

	if err = db.Insert(ctx, units); err != nil {
		return err
	}
	hooks, err := webhook.CopyDefaultWebhooksToRepo(ctx, repo.ID)
	if err != nil {
		return fmt.Errorf("CopyDefaultWebhooksToRepo: %w", err)
	}
	if err = repo_model.RecordRepo(ctx, "repo.repository.created", repo, map[string]any{
		"is_private": repo.IsPrivate, "is_template": repo.IsTemplate, "is_mirror": repo.IsMirror, "fork_id": repo.ForkID,
		"template_id": repo.TemplateID, "counts": map[string]any{"webhooks": hooks},
	}); err != nil {
		return err
	}
	// a fork or mirror is a copy of another repository: only repositories of their own get the protection
	if !isFork && !repo.IsMirror {
		if protect, err := git_model.DefaultBranchProtectionEnabled(ctx, u); err != nil {
			return fmt.Errorf("DefaultBranchProtectionEnabled: %w", err)
		} else if protect {
			if err := git_model.ProtectDefaultBranch(ctx, repo); err != nil {
				return fmt.Errorf("ProtectDefaultBranch: %w", err)
			}
		}
	}

	// Remember visibility preference.
	u.LastRepoVisibility = repo.IsPrivate
	if err = user_model.UpdateUserCols(ctx, u, "last_repo_visibility"); err != nil {
		return fmt.Errorf("UpdateUserCols: %w", err)
	}

	if err = user_model.IncrUserRepoNum(ctx, u.ID); err != nil {
		return fmt.Errorf("IncrUserRepoNum: %w", err)
	}
	u.NumRepos++

	// Give access to all members in teams with access to all repositories.
	if u.IsOrganization() {
		teams, err := organization.FindOrgTeams(ctx, u.ID)
		if err != nil {
			return fmt.Errorf("FindOrgTeams: %w", err)
		}
		for _, t := range teams {
			if t.IncludesAllRepositories {
				if err := models.AddRepository(ctx, t, repo); err != nil {
					return fmt.Errorf("AddRepository: %w", err)
				}
			}
		}
		// before the creator check below, so access through a linked project is revoked by unlinking it
		if err := models.AddRepoGroupTeams(ctx, repo); err != nil {
			return fmt.Errorf("AddRepoGroupTeams: %w", err)
		}

		if isAdmin, err := access_model.IsUserRepoAdmin(ctx, repo, doer); err != nil {
			return fmt.Errorf("IsUserRepoAdmin: %w", err)
		} else if !isAdmin {
			// Make creator repo admin if it wasn't assigned automatically
			if err = AddCollaborator(ctx, repo, doer, perm.AccessModeAdmin); err != nil {
				return fmt.Errorf("AddCollaborator: %w", err)
			}
		}
	} else if err = access_model.RecalculateAccesses(ctx, repo); err != nil {
		// Organization automatically called this in AddRepository method.
		return fmt.Errorf("RecalculateAccesses: %w", err)
	}

	if setting.Service.AutoWatchNewRepos {
		if err = repo_model.WatchIfAutoWatchNewRepos(ctx, doer.ID, repo.ID); err != nil {
			return fmt.Errorf("WatchRepo: %w", err)
		}
	}

	return nil
}

const notRegularFileMode = os.ModeSymlink | os.ModeNamedPipe | os.ModeSocket | os.ModeDevice | os.ModeCharDevice | os.ModeIrregular

// GetDirectorySize returns the disk consumption for a given path (0 for a missing one)
func GetDirectorySize(path string) (int64, error) {
	var size int64
	err := filepath.WalkDir(path, func(_ string, entry os.DirEntry, err error) error {
		if os.IsNotExist(err) { // ignore the error because some files (like temp/lock file) may be deleted during traversing.
			return nil
		} else if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if os.IsNotExist(err) { // ignore the error as above
			return nil
		} else if err != nil {
			return err
		}
		if (info.Mode() & notRegularFileMode) == 0 {
			size += info.Size()
		}
		return nil
	})
	return size, err
}

// UpdateRepoSize updates the repository and wiki sizes, calculating them using GetDirectorySize
func UpdateRepoSize(ctx context.Context, repo *repo_model.Repository) error {
	size, err := GetDirectorySize(repo.RepoPath())
	if err != nil {
		return fmt.Errorf("updateSize: %w", err)
	}
	wikiSize, err := GetDirectorySize(repo.WikiPath()) // 0 without a wiki
	if err != nil {
		return fmt.Errorf("updateSize: %w", err)
	}

	lfsSize, err := git_model.GetRepoLFSSize(ctx, repo.ID)
	if err != nil {
		return fmt.Errorf("updateSize: GetLFSMetaObjects: %w", err)
	}

	return repo_model.UpdateRepoSize(ctx, repo.ID, size, lfsSize, wikiSize)
}

// CheckDaemonExportOK creates/removes git-daemon-export-ok for git-daemon...
func CheckDaemonExportOK(ctx context.Context, repo *repo_model.Repository) error {
	// a file in the git directory: a storage switch waits, and the location is read once held
	return WithWrite(ctx, repo, func(ctx context.Context) error { return checkDaemonExportOK(ctx, repo) })
}

func checkDaemonExportOK(ctx context.Context, repo *repo_model.Repository) error {
	if err := repo.LoadOwner(ctx); err != nil {
		return err
	}

	// Create/Remove git-daemon-export-ok for git-daemon...
	daemonExportFile := path.Join(repo.RepoPath(), `git-daemon-export-ok`)

	isExist, err := util.IsExist(daemonExportFile)
	if err != nil {
		log.Error("Unable to check if %s exists. Error: %v", daemonExportFile, err)
		return err
	}

	isPublic := !repo.IsPrivate && repo.Owner.Visibility == api.VisibleTypePublic
	if !isPublic && isExist {
		if err = util.Remove(daemonExportFile); err != nil {
			log.Error("Failed to remove %s: %v", daemonExportFile, err)
		}
	} else if isPublic && !isExist {
		if f, err := os.Create(daemonExportFile); err != nil {
			log.Error("Failed to create %s: %v", daemonExportFile, err)
		} else {
			f.Close()
		}
	}

	return nil
}

// UpdateRepository updates a repository with db context
func UpdateRepository(ctx context.Context, repo *repo_model.Repository, visibilityChanged bool) (err error) {
	repo.LowerName = strings.ToLower(repo.Name)

	e := db.GetEngine(ctx)

	// If the repository was reported as abusive, a shadow copy should be created before first update.
	if err := repo_model.IfNeededCreateShadowCopyForRepository(ctx, repo, true); err != nil {
		return err
	}

	var stored struct {
		DefaultBranch string
		StorageShare  string
		StorageFolder string
	}
	if _, err = e.Table("repository").Where("id = ?", repo.ID).Cols("default_branch", "storage_share", "storage_folder").Get(&stored); err != nil {
		return err
	}
	storedDefaultBranch := stored.DefaultBranch
	// the location is written only by its own paths (creation, renames, moves): a repo loaded before a storage switch
	// must not point it back at the old copy
	repo.StorageShare, repo.StorageFolder = stored.StorageShare, stored.StorageFolder
	if err = repo_model.RecordRepoChange(ctx, repo); err != nil {
		return err
	}
	if _, err = e.ID(repo.ID).AllCols().Omit("is_archived", "archived_unix", "archived_by_org", "storage_share", "storage_folder").Update(repo); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	if storedDefaultBranch != repo.DefaultBranch {
		if err = git_model.FollowDefaultBranch(ctx, repo); err != nil {
			return fmt.Errorf("FollowDefaultBranch: %w", err)
		}
	}

	if err = UpdateRepoSize(ctx, repo); err != nil {
		log.Error("Failed to update size for repository: %v", err)
	}

	if visibilityChanged {
		return ApplyVisibilityChange(ctx, repo)
	}
	return nil
}

// ApplyVisibilityChange updates what follows the visibility of repo, which was just changed: access, the privacy of
// its actions, stars, the git-daemon export, its forks and the issue indexer.
func ApplyVisibilityChange(ctx context.Context, repo *repo_model.Repository) (err error) {
	e := db.GetEngine(ctx)
	if err = repo.LoadOwner(ctx); err != nil {
		return fmt.Errorf("LoadOwner: %w", err)
	}
	// The access table drops read rows on public repositories, so it must be
	// recalculated for every owner type when visibility changes.
	if err = access_model.RecalculateAccesses(ctx, repo); err != nil {
		return fmt.Errorf("RecalculateAccesses: %w", err)
	}

	// If repo has become private, we need to set its actions to private.
	if repo.IsPrivate {
		_, err = e.Where("repo_id = ?", repo.ID).Cols("is_private").Update(&activities_model.Action{
			IsPrivate: true,
		})
		if err != nil {
			return err
		}

		if err = repo_model.ClearRepoStars(ctx, repo.ID); err != nil {
			return err
		}
	}

	// Create/Remove git-daemon-export-ok for git-daemon...
	if err := CheckDaemonExportOK(ctx, repo); err != nil {
		return err
	}

	forkRepos, err := repo_model.GetRepositoriesByForkID(ctx, repo.ID)
	if err != nil {
		return fmt.Errorf("getRepositoriesByForkID: %w", err)
	}
	private := repo.IsPrivate || repo.Owner.Visibility == api.VisibleTypePrivate
	for i := range forkRepos {
		if !private && forkRepos[i].IsPrivate {
			if err = forkRepos[i].LoadOwner(ctx); err != nil {
				return err
			}
			// a personal fork stays private where the site policy refuses public personal repositories
			if CheckPersonalRepoPolicy(ctx, nil, forkRepos[i].Owner, false) != nil {
				continue
			}
		}
		forkRepos[i].IsPrivate = private
		if err = UpdateRepository(ctx, forkRepos[i], true); err != nil {
			return fmt.Errorf("updateRepository[%d]: %w", forkRepos[i].ID, err)
		}
	}

	// If visibility is changed, we need to update the issue indexer.
	// Since the data in the issue indexer have field to indicate if the repo is public or not.
	issue_indexer.UpdateRepoIndexer(ctx, repo.ID)
	return nil
}
