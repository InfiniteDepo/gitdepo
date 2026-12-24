// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package projectsnapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	// Reason of a skip: purged (a secret purge flagged it), moved (to another organization), "moved to <project>" (or
	// to the organization root: its live copy is there), trashed, not_ready, mirror, archived (in place), name_taken;
	// added (in the project now, not in the snapshot: left as it is)
	Reason string `json:"reason,omitempty"`
	// NewRepoID is the repository a recreated one is now.
	NewRepoID int64 `json:"new_repo_id,omitempty"`
}

// Report is the result of Restore.
type Report struct {
	GroupID int64      `json:"group_id"`
	Repos   []*Outcome `json:"repos"`
}

// Lines writes the report as text, one line per repository; one the restore didn't get to is "not restored".
func (r *Report) Lines() []string {
	var lines []string
	for _, o := range r.Repos {
		result := o.Result
		if result == "" {
			result = "not restored"
		}
		line := fmt.Sprintf("  %s (%d): %s", o.Name, o.RepoID, result)
		if o.Reason != "" {
			line += ", " + o.Reason
		}
		if o.NewRepoID != 0 && o.NewRepoID != o.RepoID {
			line += fmt.Sprintf(", now repository %d", o.NewRepoID)
		}
		lines = append(lines, line)
	}
	return lines
}

// checked is a repository of the snapshot that passed the checks, with what the restore does with it.
type checked struct {
	entry  repo_model.ProjectSnapshotRepo
	src    string
	target *repo_model.Repository // nil: create it
	// live is the repository a restore into a new project copies, while it exists: its write lock is held shared, so
	// a secret purge of it doesn't run meanwhile
	live *repo_model.Repository
	// archive the created repository: its live copy is archived (a restore into a new project)
	archive bool
	out     *Outcome
}

// Restore restores a project's repositories from a snapshot: in place, or into a new project of its organization.
// Every repository of the snapshot is checked first (git fsck --connectivity-only of its copy in the snapshot), so a
// damaged snapshot changes nothing. In place, a repository still in the project gets its branches and tags back
// (forced), one deleted since is created again under its name; one added since is left as it is. In both modes one
// that moved out of the project (its live copy is elsewhere), is in the trash, is a mirror, or was purged since the
// snapshot was started is skipped; into a new project, one archived now is created archived. The repositories being restored are read-only meanwhile: their write
// locks are held exclusively for the whole restore, and every check runs again once they are held. Git data only:
// the wiki, LFS objects, issues and pull requests stay as they are (pull requests: services/pullexport).
func Restore(ctx context.Context, doer *user_model.User, opts RestoreOptions) (*Report, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, ErrReadOnly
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
	var inPlace *repo_model.RepoGroup
	if opts.NewProject == "" {
		if inPlace, err = repo_model.GetRepoGroupByID(ctx, s.OwnerID, s.GroupID); err != nil {
			return nil, fmt.Errorf("the snapshot's project is gone, restore it into a new project: %w", err)
		}
	} else if err := repo_model.IsUsableGroupName(opts.NewProject); err != nil {
		return nil, err
	}

	root := snapshotter.SnapshotPath(s.Share, s.SnapshotID)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("snapshot %s of share %s can't be read at %s: %w", s.SnapshotID, s.Share, root, err)
	}
	report := &Report{}
	var todo []*checked
	inSnapshot := map[int64]bool{}
	for _, e := range s.Repos {
		inSnapshot[e.ID] = true
		c := &checked{entry: e, out: &Outcome{RepoID: e.ID, Name: e.Name}}
		report.Repos = append(report.Repos, c.out)
		if skip, err := check(ctx, s, c, inPlace); err != nil {
			return nil, err
		} else if skip {
			continue
		}
		if c.src, err = snapshotCopy(realRoot, e.Folder); err != nil {
			return nil, fmt.Errorf("snapshot %d, repository %d: %w", s.ID, e.ID, err)
		}
		if _, stderr, err := git.NewCommand(ctx, "fsck", "--connectivity-only", "--no-dangling").RunStdString(&git.RunOpts{Dir: c.src}); err != nil {
			return nil, fmt.Errorf("repository %d (%s) in snapshot %d is damaged: %w", e.ID, e.Name, s.ID, git.ConcatenateError(err, stderr))
		}
		todo = append(todo, c)
	}
	group := inPlace
	if inPlace != nil {
		now, err := shareRepos(ctx, inPlace.ID, inPlace.StorageShare())
		if err != nil {
			return nil, err
		}
		for _, r := range now {
			if !inSnapshot[r.ID] {
				report.Repos = append(report.Repos, &Outcome{Name: r.Name, NewRepoID: r.ID, Result: "skipped", Reason: "added"})
			}
		}
	} else if group, err = newProject(ctx, s, owner, opts.NewProject); err != nil {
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

	// read-only from here: every existing target's write lock, by ascending ID (the order of s.Repos); into a new
	// project, the copied repositories' write locks shared
	held := ctx
	locked := map[int64]bool{}
	for _, c := range todo {
		var lockCtx context.Context
		var release func()
		switch {
		case c.target != nil:
			lockCtx, release, err = repo_module.LockWriteExclusive(held, c.target.ID)
		case c.live != nil:
			lockCtx, release, err = repo_module.LockWrite(held, c.live)
		default:
			continue
		}
		if err != nil {
			return report, err
		}
		defer release()
		held = lockCtx
		locked[c.lockedID()] = true
	}
	// a purge, move or delete that held a lock meanwhile has ended: decide again on the rows as they are now
	if s, err = repo_model.GetProjectSnapshot(held, s.ID); err != nil {
		return report, err
	}
	var run []*checked
	for _, c := range todo {
		if skip, err := check(held, s, c, inPlace); err != nil {
			return report, err
		} else if skip {
			continue
		}
		if id := c.lockedID(); id != 0 && !locked[id] {
			return report, fmt.Errorf("repository %d changed while the restore started: run it again", id)
		}
		run = append(run, c)
	}
	for _, c := range run {
		if err := restoreOne(held, doer, owner, group, s, c); err != nil {
			return report, fmt.Errorf("repository %d (%s): %w; so far:\n%s", c.entry.ID, c.entry.Name, err, strings.Join(report.Lines(), "\n"))
		}
	}
	return report, nil
}

// lockedID is the repository whose write lock the restore holds for c, 0 for none.
func (c *checked) lockedID() int64 {
	switch {
	case c.target != nil:
		return c.target.ID
	case c.live != nil:
		return c.live.ID
	}
	return 0
}

// snapshotCopy returns the directory of a repository in the snapshot at root (symlinks resolved): it and its objects
// must be inside the snapshot, so a symlink or an alternates file in the share can't point a restore at other files.
func snapshotCopy(root, folder string) (string, error) {
	if !repostorage.ValidFolder(folder) {
		return "", errors.New("the snapshot names an invalid folder")
	}
	src, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(folder)))
	if err != nil {
		return "", err
	}
	if !inside(root, src) {
		return "", fmt.Errorf("%s is outside the snapshot", folder)
	}
	// a copy without objects is left to the fsck that follows
	if objects, err := filepath.EvalSymlinks(filepath.Join(src, "objects")); err != nil && !os.IsNotExist(err) {
		return "", err
	} else if err == nil && !inside(src, objects) {
		return "", fmt.Errorf("the objects of %s are outside the snapshot", folder)
	}
	if _, err := os.Lstat(filepath.Join(src, "objects", "info", "alternates")); err == nil {
		return "", fmt.Errorf("%s borrows objects from another repository (objects/info/alternates)", folder)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return src, nil
}

// inside reports whether path is below dir (both resolved).
func inside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// newProject creates the project a restore goes to. A project of that name is taken only if a restore of this
// snapshot created it and it is still empty: a run refused while the new project's share was prepared is run again
// with the same name.
func newProject(ctx context.Context, s *repo_model.ProjectSnapshot, owner *user_model.User, name string) (*repo_model.RepoGroup, error) {
	group, err := repo_model.GetRepoGroupByName(ctx, owner.ID, name)
	if errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		err = db.WithTx(ctx, func(ctx context.Context) error {
			if group, err = repo_model.CreateRepoGroup(ctx, owner, name, ""); err != nil {
				return err
			}
			return repo_model.AddProjectSnapshotRestoredGroup(ctx, s.ID, group.ID)
		})
		return group, err
	} else if err != nil {
		return nil, err
	}
	if !slices.Contains(s.RestoredGroupIDs, group.ID) {
		return nil, util.NewAlreadyExistErrorf("project %s exists: name a new project", name)
	}
	n, err := db.GetEngine(ctx).Where("group_id = ?", group.ID).Count(new(repo_model.Repository))
	if err != nil {
		return nil, err
	} else if n > 0 {
		return nil, util.NewAlreadyExistErrorf("project %s exists and is not empty", name)
	}
	return group, nil
}

// check decides what the restore does with a repository of the snapshot: skip (c.out says why), or restore it into
// c.target (nil: create it). inPlace is the snapshot's project for an in-place restore, nil for a new project.
func check(ctx context.Context, s *repo_model.ProjectSnapshot, c *checked, inPlace *repo_model.RepoGroup) (bool, error) {
	c.target, c.live, c.archive = nil, nil, false
	reason, err := checkReason(ctx, s, c, inPlace)
	if err != nil {
		return false, err
	}
	if reason != "" {
		c.target = nil
		c.out.Result, c.out.Reason = "skipped", reason
		return true, nil
	}
	c.out.Result, c.out.Reason = "", ""
	return false, nil
}

func checkReason(ctx context.Context, s *repo_model.ProjectSnapshot, c *checked, inPlace *repo_model.RepoGroup) (string, error) {
	if purged, err := purgedIn(ctx, s, c.entry.ID); err != nil || purged {
		return "purged", err
	}
	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, c.entry.ID)
	if repo_model.IsErrRepoNotExist(err) {
		if inPlace == nil {
			return "", nil
		}
		taken, err := repo_model.IsNameTaken(ctx, inPlace.OwnerID, inPlace.ID, c.entry.Name)
		if err != nil || taken {
			return "name_taken", err
		}
		return "", nil
	} else if err != nil {
		return "", err
	}
	switch {
	case repo.OwnerID != s.OwnerID:
		return "moved", nil
	case repo.GroupID != s.GroupID && repo.GroupID == 0:
		return "moved to the organization root", nil
	case repo.GroupID != s.GroupID:
		return "moved to " + repo.GroupName, nil
	case repo.IsTrashed():
		return "trashed", nil
	case repo.IsMirror:
		return "mirror", nil
	case inPlace == nil:
		c.live, c.archive = repo, repo.IsArchived // copied into the new project as it is now
		return "", nil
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

// purgedIn reports whether the repository's copy in the snapshot may hold objects a secret purge removed: flagged,
// or a purge of the repository (or of one restored from it) ended after the snapshot started.
func purgedIn(ctx context.Context, s *repo_model.ProjectSnapshot, repoID int64) (bool, error) {
	if s.IsPurged(repoID) {
		return true, nil
	}
	ids, err := repo_model.ProjectSnapshotDescendants(ctx, repoID)
	if err != nil {
		return false, err
	}
	return repo_model.PurgedSince(ctx, ids, s.CreatedUnix)
}

// restoreOne fills one repository from its copy in the snapshot, creating it first when needed.
func restoreOne(ctx context.Context, doer, owner *user_model.User, group *repo_model.RepoGroup, s *repo_model.ProjectSnapshot, c *checked) error {
	data := map[string]any{"snapshot_id": s.ID, "source_repo_id": c.entry.ID}
	if c.target != nil {
		c.out.Result = "restored"
		if err := repobundle.Fill(ctx, doer, c.target, c.src, c.entry.DefaultBranch, true, "repo.repository.restored_from_snapshot", data); err != nil {
			c.out.Result = "partly restored"
			return err
		}
		return nil
	}
	repo, err := repo_service.CreateRepositoryDirectly(ctx, doer, owner, repo_service.CreateRepoOptions{
		Name: c.entry.Name, GroupID: group.ID, IsPrivate: true, DefaultBranch: c.entry.DefaultBranch, ObjectFormatName: c.entry.ObjectFormat,
	})
	if err != nil {
		c.out.Result = "not restored"
		return err
	}
	c.out.Result, c.out.NewRepoID = "recreated", repo.ID
	// a purge of the new repository flags the snapshots that hold its source too
	err = repo_model.InsertProjectSnapshotLineage(ctx, repo.ID, c.entry.ID, s.ID)
	if err == nil {
		err = repo_module.WithWrite(ctx, repo, func(ctx context.Context) error {
			return repobundle.Fill(ctx, doer, repo, c.src, c.entry.DefaultBranch, false, "repo.repository.restored_from_snapshot", data)
		})
	}
	if err == nil && c.archive {
		err = repo_service.SetArchiveRepoState(ctx, repo, true)
	}
	// a second look, should a purge of the source have run anyway: the copy must not outlive it
	purged := false
	if err == nil {
		var now *repo_model.ProjectSnapshot
		if now, err = repo_model.GetProjectSnapshot(ctx, s.ID); err == nil {
			purged, err = purgedIn(ctx, now, c.entry.ID)
		}
	}
	if err == nil && !purged {
		return nil
	}
	c.out.Result, c.out.Reason = "not restored", ""
	if purged {
		c.out.Result, c.out.Reason = "skipped", "purged"
	}
	// the request may be gone: the cleanup must not stop with it
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	if delErr := repo_service.DeleteRepositoryDirectly(cleanupCtx, repo.ID, repo_service.DeleteRepositoryOpts{}); delErr != nil {
		log.Error("Delete repository %d after a failed restore: %v", repo.ID, delErr)
		c.out.Reason = strings.TrimPrefix(c.out.Reason+", ", ", ") + fmt.Sprintf("left over as repository %d: delete it", repo.ID)
		return errors.Join(err, delErr)
	}
	c.out.NewRepoID = 0
	return err
}
