// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package projectsnapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/services/repobundle"
	repo_service "forgejo.org/services/repository"
)

// RestoreOptions choose the snapshot and where it is restored.
type RestoreOptions struct {
	SnapshotID int64
	// NewProject restores into a new project of this name in the snapshot's organization; "" restores in place.
	NewProject string
}

// Outcome is what the restore did with one repository.
type Outcome struct {
	RepoID int64  `json:"repo_id"` // the repository in the snapshot; 0 for one added since
	Name   string `json:"name"`
	// Result: restored (in place), recreated (deleted since the snapshot, or into a new project), or skipped
	Result string `json:"result"`
	// Reason of a skip: purged (a secret purge flagged it), moved (it left the project), trashed, not_ready, mirror,
	// archived, name_taken; added (in the project now, not in the snapshot: left as it is)
	Reason string `json:"reason,omitempty"`
	// NewRepoID is the repository a recreated one is now.
	NewRepoID int64 `json:"new_repo_id,omitempty"`
}

// Report is the result of Restore.
type Report struct {
	GroupID int64      `json:"group_id"`
	Repos   []*Outcome `json:"repos"`
}

// checked is a repository of the snapshot that passed the checks, with what the restore does with it.
type checked struct {
	entry  repo_model.ProjectSnapshotRepo
	src    string
	target *repo_model.Repository // nil: create it
	out    *Outcome
}

// Restore restores a project's repositories from a snapshot: in place, or into a new project of its organization.
// Every repository of the snapshot is checked first (git fsck --connectivity-only of its copy in the snapshot), so a
// damaged snapshot changes nothing. In place, a repository still in the project gets its branches and tags back
// (forced), one deleted since is created again under its name; one added since is left as it is, and one that moved
// out of the project, is in the trash or was flagged by a secret purge is skipped. The repositories being restored
// are read-only meanwhile: their write locks are held exclusively for the whole restore. Git data only: the wiki,
// LFS objects, issues and pull requests stay as they are (pull requests: services/pullexport).
func Restore(ctx context.Context, doer *user_model.User, opts RestoreOptions) (*Report, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, util.NewPermissionDeniedErrorf("the instance is in maintenance mode")
	}
	snapshotter := repostorage.GetSnapshotter()
	if snapshotter == nil {
		return nil, ErrNoSnapshots
	}
	s, err := repo_model.GetProjectSnapshot(ctx, opts.SnapshotID)
	if err != nil {
		return nil, err
	}
	owner, err := user_model.GetUserByID(ctx, s.OwnerID)
	if err != nil {
		return nil, err
	}
	var group *repo_model.RepoGroup
	if opts.NewProject == "" {
		if group, err = repo_model.GetRepoGroupByID(ctx, s.OwnerID, s.GroupID); err != nil {
			return nil, fmt.Errorf("the snapshot's project is gone, restore it into a new project: %w", err)
		}
	} else if err := repo_model.IsUsableGroupName(opts.NewProject); err != nil {
		return nil, err
	}

	root := snapshotter.SnapshotPath(s.Share, s.SnapshotID)
	if _, err := os.Stat(root); err != nil {
		return nil, fmt.Errorf("snapshot %s of share %s can't be read at %s: %w", s.SnapshotID, s.Share, root, err)
	}
	report := &Report{}
	var todo []*checked
	inSnapshot := map[int64]bool{}
	for _, e := range s.Repos {
		inSnapshot[e.ID] = true
		out := &Outcome{RepoID: e.ID, Name: e.Name}
		report.Repos = append(report.Repos, out)
		if s.IsPurged(e.ID) {
			out.Result, out.Reason = "skipped", "purged"
			continue
		}
		c := &checked{entry: e, out: out}
		if !repostorage.ValidFolder(e.Folder) {
			return nil, fmt.Errorf("snapshot %d names an invalid folder for repository %d", s.ID, e.ID)
		}
		c.src = filepath.Join(root, filepath.FromSlash(e.Folder))
		if _, stderr, err := git.NewCommand(ctx, "fsck", "--connectivity-only", "--no-dangling").RunStdString(&git.RunOpts{Dir: c.src}); err != nil {
			return nil, fmt.Errorf("repository %d (%s) in snapshot %d is damaged: %w", e.ID, e.Name, s.ID, git.ConcatenateError(err, stderr))
		}
		if group != nil {
			if c.out.Reason, err = checkInPlace(ctx, c, group); err != nil {
				return nil, err
			}
			if c.out.Reason != "" {
				c.out.Result = "skipped"
				continue
			}
		}
		todo = append(todo, c)
	}
	if group != nil {
		now, err := shareRepos(ctx, group.ID, group.StorageShare())
		if err != nil {
			return nil, err
		}
		for _, r := range now {
			if !inSnapshot[r.ID] {
				report.Repos = append(report.Repos, &Outcome{Name: r.Name, NewRepoID: r.ID, Result: "skipped", Reason: "added"})
			}
		}
	} else if group, err = newProject(ctx, owner, opts.NewProject); err != nil {
		return nil, err
	}
	report.GroupID = group.ID
	// a share being prepared (a new Azure account takes minutes) is refused before anything is written: run again
	if err := repostorage.GetProvider().CreateShare(ctx, group.StorageShare()); err != nil {
		return report, err
	}

	// recorded before anything changes: a restore that can't be recorded doesn't run
	if err := repo_model.RecordProject(ctx, "org.project.restored_from_snapshot", group, map[string]any{
		"snapshot_id": s.ID, "snapshot": s.SnapshotID, "share": s.Share, "from_group_id": s.GroupID,
		"counts": map[string]any{"repos": len(todo)},
	}); err != nil {
		return nil, err
	}

	// read-only from here: every existing target's write lock, by ascending ID (the order of s.Repos)
	held := ctx
	for _, c := range todo {
		if c.target == nil {
			continue
		}
		lockCtx, release, err := repo_module.LockWriteExclusive(held, c.target.ID)
		if err != nil {
			return report, err
		}
		defer release()
		held = lockCtx
	}
	for _, c := range todo {
		if err := restoreOne(held, doer, owner, group, s, c); err != nil {
			return report, fmt.Errorf("repository %d (%s): %w", c.entry.ID, c.entry.Name, err)
		}
	}
	return report, nil
}

// newProject creates the project a restore goes to, or takes an empty one of that name: a run refused while the new
// project's share was being prepared is run again with the same name.
func newProject(ctx context.Context, owner *user_model.User, name string) (*repo_model.RepoGroup, error) {
	group, err := repo_model.GetRepoGroupByName(ctx, owner.ID, name)
	if errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		return repo_model.CreateRepoGroup(ctx, owner, name, "")
	} else if err != nil {
		return nil, err
	}
	n, err := db.GetEngine(ctx).Where("group_id = ?", group.ID).Count(new(repo_model.Repository))
	if err != nil {
		return nil, err
	} else if n > 0 {
		return nil, util.NewAlreadyExistErrorf("project %s exists and is not empty", name)
	}
	return group, nil
}

// checkInPlace decides an in-place restore of a repository: the reason to skip it, or "" with c.target set (nil to
// create it again).
func checkInPlace(ctx context.Context, c *checked, group *repo_model.RepoGroup) (string, error) {
	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, c.entry.ID)
	if repo_model.IsErrRepoNotExist(err) {
		taken, err := repo_model.IsNameTaken(ctx, group.OwnerID, group.ID, c.entry.Name)
		if err != nil || taken {
			return "name_taken", err
		}
		return "", nil
	} else if err != nil {
		return "", err
	}
	switch {
	case repo.OwnerID != group.OwnerID || repo.GroupID != group.ID:
		return "moved", nil
	case repo.IsTrashed():
		return "trashed", nil
	case repo.IsMirror:
		return "mirror", nil
	case repo.IsArchived:
		return "archived", nil
	case repo.Status != repo_model.RepositoryReady:
		return "not_ready", nil
	case repo.ObjectFormatName != c.entry.ObjectFormat:
		return "", fmt.Errorf("repository %d uses %s now, %s in the snapshot", repo.ID, repo.ObjectFormatName, c.entry.ObjectFormat)
	}
	c.target = repo
	return "", nil
}

// restoreOne fills one repository from its copy in the snapshot, creating it first when needed.
func restoreOne(ctx context.Context, doer, owner *user_model.User, group *repo_model.RepoGroup, s *repo_model.ProjectSnapshot, c *checked) error {
	data := map[string]any{"snapshot_id": s.ID, "source_repo_id": c.entry.ID}
	if c.target != nil {
		c.out.Result = "restored"
		return repobundle.Fill(ctx, doer, c.target, c.src, c.entry.DefaultBranch, true, "repo.repository.restored_from_snapshot", data)
	}
	repo, err := repo_service.CreateRepositoryDirectly(ctx, doer, owner, repo_service.CreateRepoOptions{
		Name: c.entry.Name, GroupID: group.ID, IsPrivate: true, DefaultBranch: c.entry.DefaultBranch, ObjectFormatName: c.entry.ObjectFormat,
	})
	if err != nil {
		return err
	}
	c.out.Result, c.out.NewRepoID = "recreated", repo.ID
	if err := repo_module.WithWrite(ctx, repo, func(ctx context.Context) error {
		return repobundle.Fill(ctx, doer, repo, c.src, c.entry.DefaultBranch, false, "repo.repository.restored_from_snapshot", data)
	}); err != nil {
		// the request may be gone: the cleanup must not stop with it
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if err := repo_service.DeleteRepositoryDirectly(cleanupCtx, repo.ID, repo_service.DeleteRepositoryOpts{}); err != nil {
			log.Error("Delete repository %d after a failed restore: %v", repo.ID, err)
		}
		return err
	}
	return nil
}
