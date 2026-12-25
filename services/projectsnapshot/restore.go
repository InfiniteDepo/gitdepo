// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package projectsnapshot

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/process"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	pull_service "forgejo.org/services/pull"
	"forgejo.org/services/repobundle"
	repo_service "forgejo.org/services/repository"
)

// RestoreOptions choose the snapshot and where it is restored.
type RestoreOptions struct {
	SnapshotID int64
	// NewProject restores into a new project of this name in the snapshot's organization; "" restores in place.
	NewProject string
	// Wikis restores each repository's wiki from the snapshot too. Off by default: a secret purge doesn't cover wikis,
	// so the snapshot's copy of a wiki may hold history removed since.
	Wikis bool
	// DryRun runs every check (fsck included) and reports what a restore would do, changing nothing.
	DryRun bool
	// Progress, if set, is called with the report as it grows: after the checks and after each repository.
	Progress func(*Report)
}

// ErrRestoreRunning refuses a second restore of a project while one runs.
var ErrRestoreRunning = util.NewAlreadyExistErrorf("a restore of this project is running")

// restoreLock is held for every restore (and dry run) of a snapshot of the project: one runs at a time.
func restoreLock(ctx context.Context, groupID int64) (context.Context, globallock.ReleaseFunc, error) {
	ok, held, release, err := globallock.TryLock(ctx, fmt.Sprintf("project_restore_%d", groupID))
	if err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, nil, ErrRestoreRunning
	}
	return held, release, nil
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
	// Wiki tells that the snapshot's copy of the wiki was restored with the repository.
	Wiki bool `json:"wiki,omitempty"`
	// PullRefs is the number of pull request refs (refs/pull/<n>/head) restored for pull requests that still exist.
	PullRefs int `json:"pull_refs,omitempty"`
	// ForkPullRefs are the pull requests (by number) from forks whose refs a restore into a new project leaves out.
	ForkPullRefs []int64 `json:"fork_pull_refs,omitempty"`
}

// Report is the result of Restore.
type Report struct {
	GroupID int64      `json:"project_id"`
	DryRun  bool       `json:"dry_run,omitempty"`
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
		if o.Wiki {
			line += ", with its wiki"
		}
		if o.PullRefs > 0 {
			line += fmt.Sprintf(", %d pull request refs", o.PullRefs)
		}
		if len(o.ForkPullRefs) > 0 {
			line += fmt.Sprintf(", refs of %d pull requests from forks left out", len(o.ForkPullRefs))
		}
		lines = append(lines, line)
	}
	return lines
}

// checked is a repository of the snapshot that passed the checks, with what the restore does with it.
type checked struct {
	entry repo_model.ProjectSnapshotRepo
	src   string
	// wikiSrc is the wiki's copy in the snapshot, "" when the snapshot holds no wiki of the repository
	wikiSrc string
	target  *repo_model.Repository // nil: create it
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
// locks are held exclusively for the whole restore, and every check runs again once they are held. With opts.Wikis a
// repository's wiki goes with it (skipped with it). The refs/pull/<n>/head of its pull requests that still exist come
// back too (into a new project: of the live repository's pull requests from the repository itself, not from forks),
// and in place the pull requests are then updated as after a push of each restored branch; LFS objects, issues and
// pull request rows stay as they are (pull requests: services/pullexport). One restore of a project's snapshots runs
// at a time (ErrRestoreRunning).
func Restore(ctx context.Context, doer *user_model.User, opts RestoreOptions) (*Report, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, ErrReadOnly
	}
	if repostorage.GetSnapshotter() == nil {
		return nil, ErrNoSnapshots
	}
	s, err := repo_model.GetProjectSnapshot(ctx, opts.SnapshotID)
	if err != nil {
		return nil, err
	}
	held, release, err := restoreLock(ctx, s.GroupID)
	if err != nil {
		return nil, err
	}
	defer release()
	report, err := restore(held, doer, s, opts)
	if err != nil && report != nil {
		err = fmt.Errorf("%w; so far:\n%s", err, strings.Join(report.Lines(), "\n"))
	}
	return report, err
}

// restore is Restore with the project's restore lock held.
func restore(ctx context.Context, doer *user_model.User, s *repo_model.ProjectSnapshot, opts RestoreOptions) (*Report, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, ErrReadOnly
	}
	snapshotter := repostorage.GetSnapshotter()
	if snapshotter == nil {
		return nil, ErrNoSnapshots
	}
	progress := opts.Progress
	if progress == nil {
		progress = func(*Report) {}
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
	report := &Report{DryRun: opts.DryRun}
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
		if !opts.Wikis {
			// left as it is
		} else if c.wikiSrc, err = wikiCopy(ctx, realRoot, e.Folder); err != nil {
			return nil, fmt.Errorf("the wiki of repository %d (%s) in snapshot %d: %w", e.ID, e.Name, s.ID, err)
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
	} else if opts.DryRun {
		if _, err := existingNewProject(ctx, s, owner, opts.NewProject); err != nil && !errors.Is(err, repo_model.ErrRepoGroupNotExist) {
			return nil, err
		}
	} else if group, err = newProject(ctx, s, owner, opts.NewProject); err != nil {
		return nil, err
	}
	if opts.DryRun {
		for _, c := range todo {
			if err := c.preview(ctx); err != nil {
				return nil, err
			}
		}
		if inPlace != nil {
			report.GroupID = inPlace.ID
		}
		progress(report)
		return report, nil
	}
	report.GroupID = group.ID
	progress(report)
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
		// read-only maintenance switched on meanwhile: stop before the next repository
		if setting.GetMaintenance(held).ReadOnly() {
			return report, ErrReadOnly
		}
		err := restoreOne(held, doer, owner, group, s, c)
		progress(report)
		if err != nil {
			return report, fmt.Errorf("repository %d (%s): %w", c.entry.ID, c.entry.Name, err)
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
	group, err := existingNewProject(ctx, s, owner, name)
	if !errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		return group, err
	}
	err = db.WithTx(ctx, func(ctx context.Context) error {
		if group, err = repo_model.CreateRepoGroup(ctx, owner, name, ""); err != nil {
			return err
		}
		return repo_model.AddProjectSnapshotRestoredGroup(ctx, s.ID, group.ID)
	})
	return group, err
}

// existingNewProject returns the project of that name a restore may go on in, ErrRepoGroupNotExist if there is none,
// and refuses one it may not use.
func existingNewProject(ctx context.Context, s *repo_model.ProjectSnapshot, owner *user_model.User, name string) (*repo_model.RepoGroup, error) {
	group, err := repo_model.GetRepoGroupByName(ctx, owner.ID, name)
	if err != nil {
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
	pullRefs, forks, err := snapshotPullRefs(ctx, c.src, c.pullRepoID(), c.target == nil)
	if err != nil {
		return err
	}
	data := map[string]any{"snapshot_id": s.ID, "source_repo_id": c.entry.ID, "counts": map[string]any{
		"pull_refs": len(pullRefs), "wiki": c.wikiSrc != "",
	}}
	if c.target != nil {
		c.out.Result = "partly restored" // until every step is done
		before, err := branchTips(ctx, c.target.RepoPath())
		if err != nil {
			return err
		}
		if err := restoreWiki(ctx, c.target, c.wikiSrc); err != nil {
			return err
		}
		if err := repobundle.Fill(ctx, doer, c.target, c.src, c.entry.DefaultBranch, true, "repo.repository.restored_from_snapshot", data); err != nil {
			return err
		}
		if err := writePullRefs(ctx, c.target.RepoPath(), c.src, pullRefs); err != nil {
			return err
		}
		if err := syncPulls(ctx, doer, c.target, before); err != nil {
			return err
		}
		c.out.Result, c.out.Wiki, c.out.PullRefs = "restored", c.wikiSrc != "", len(pullRefs)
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
			if err := repobundle.Fill(ctx, doer, repo, c.src, c.entry.DefaultBranch, false, "repo.repository.restored_from_snapshot", data); err != nil {
				return err
			}
			if err := restoreWiki(ctx, repo, c.wikiSrc); err != nil {
				return err
			}
			return writePullRefs(ctx, repo.RepoPath(), c.src, pullRefs)
		})
	}
	c.out.Wiki, c.out.PullRefs, c.out.ForkPullRefs = c.wikiSrc != "", len(pullRefs), forks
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
	c.out.Result, c.out.Reason, c.out.Wiki, c.out.PullRefs, c.out.ForkPullRefs = "not restored", "", false, 0, nil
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

// pullRepoID is the repository whose pull requests decide which refs/pull/<n>/head of the copy are restored: the
// target in place, the live repository into a new project; 0 for none (a deleted repository's pull requests are gone).
func (c *checked) pullRepoID() int64 {
	return c.lockedID()
}

// preview fills the outcome a dry run reports: what the restore would do after these checks.
func (c *checked) preview(ctx context.Context) error {
	refs, forks, err := snapshotPullRefs(ctx, c.src, c.pullRepoID(), c.target == nil)
	if err != nil {
		return err
	}
	c.out.Result = "recreated"
	if c.target != nil {
		c.out.Result = "restored"
	}
	c.out.Wiki, c.out.PullRefs, c.out.ForkPullRefs = c.wikiSrc != "", len(refs), forks
	return nil
}

// wikiCopy returns the snapshot's copy of the wiki of the repository in folder, checked like the repository's (inside
// the snapshot, no alternates, git fsck); "" when the snapshot holds no wiki of it.
func wikiCopy(ctx context.Context, root, folder string) (string, error) {
	wiki := repostorage.WikiPath(folder)
	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(wiki))); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	src, err := snapshotCopy(root, wiki)
	if err != nil {
		return "", err
	}
	if _, stderr, err := git.NewCommand(ctx, "fsck", "--connectivity-only", "--no-dangling").RunStdString(&git.RunOpts{Dir: src}); err != nil {
		return "", fmt.Errorf("damaged: %w", git.ConcatenateError(err, stderr))
	}
	return src, nil
}

// restoreWiki replaces the wiki of repo with its copy at src (forced: later branches and tags are removed), creating
// it when missing; nothing when src is "" (the snapshot holds no wiki: a wiki made since is left as it is). ctx holds
// repo's write lock.
func restoreWiki(ctx context.Context, repo *repo_model.Repository, src string) error {
	if src == "" {
		return nil
	}
	dst := repo.WikiPath()
	if !repo.HasWiki() {
		if err := git.InitRepository(ctx, dst, true, repo.ObjectFormatName); err != nil {
			return fmt.Errorf("init the wiki: %w", err)
		}
	}
	if _, stderr, err := git.NewCommand(ctx, "fetch", "--atomic", "--no-tags", "--no-write-fetch-head", "--prune", "--force").
		AddDynamicArguments(src).AddArguments("+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*").
		RunStdString(&git.RunOpts{Dir: dst}); err != nil {
		return fmt.Errorf("restore the wiki: %w", git.ConcatenateError(err, stderr))
	}
	// the wiki's branch is the one its HEAD names in the snapshot, if the copy has it
	head, _, err := git.NewCommand(ctx, "symbolic-ref", "--quiet", "HEAD").RunStdString(&git.RunOpts{Dir: src})
	branch, ok := strings.CutPrefix(strings.TrimSpace(head), git.BranchPrefix)
	if err != nil || !ok || branch == repo.GetWikiBranchName() {
		return nil
	}
	if _, _, err := git.NewCommand(ctx, "rev-parse", "--verify", "--quiet").AddDynamicArguments(git.BranchPrefix + branch).
		RunStdString(&git.RunOpts{Dir: dst}); err != nil {
		return nil
	}
	if _, stderr, err := git.NewCommand(ctx, "symbolic-ref", "HEAD").AddDynamicArguments(git.BranchPrefix + branch).
		RunStdString(&git.RunOpts{Dir: dst}); err != nil {
		return git.ConcatenateError(err, stderr)
	}
	repo.WikiBranch = branch
	return repo_model.UpdateRepositoryCols(ctx, repo, "wiki_branch")
}

// snapshotPullRefs returns the refs/pull/<n>/head of the copy at src whose pull request <n> still exists in the
// repository repoID, sorted; none for repoID 0. With sameRepoOnly (a restore into a new project, which has none of the
// forks) only pull requests whose head is in repoID itself count; the numbers of the others are returned as forks.
func snapshotPullRefs(ctx context.Context, src string, repoID int64, sameRepoOnly bool) (refs []string, forks []int64, err error) {
	if repoID == 0 {
		return nil, nil, nil
	}
	var pulls []struct {
		Index      int64
		HeadRepoID int64
	}
	if err := db.GetEngine(ctx).Table("issue").Join("INNER", "pull_request", "pull_request.issue_id = issue.id").
		Where("issue.repo_id = ? AND issue.is_pull = ?", repoID, true).
		Cols("issue.`index`", "pull_request.head_repo_id").Find(&pulls); err != nil {
		return nil, nil, err
	}
	if len(pulls) == 0 {
		return nil, nil, nil
	}
	same := make(map[int64]bool, len(pulls))
	for _, p := range pulls {
		same[p.Index] = p.HeadRepoID == repoID
	}
	out, stderr, err := git.NewCommand(ctx, "for-each-ref", "--format=%(refname)").AddDynamicArguments(git.PullPrefix).
		RunStdString(&git.RunOpts{Dir: src})
	if err != nil {
		return nil, nil, git.ConcatenateError(err, stderr)
	}
	for ref := range strings.FieldsSeq(out) {
		index, ok := pullRefIndex(ref)
		isSame, exists := same[index]
		switch {
		case !ok || !exists:
		case sameRepoOnly && !isSame:
			forks = append(forks, index)
		default:
			refs = append(refs, ref)
		}
	}
	slices.Sort(refs)
	slices.Sort(forks)
	return refs, forks, nil
}

// pullRefIndex returns n of refs/pull/<n>/head, written canonically (decimal, no sign, no leading zeros).
func pullRefIndex(ref string) (int64, bool) {
	n, ok := strings.CutSuffix(strings.TrimPrefix(ref, git.PullPrefix), "/head")
	index, err := strconv.ParseInt(n, 10, 64)
	return index, ok && err == nil && index > 0 && strconv.FormatInt(index, 10) == n && strings.HasPrefix(ref, git.PullPrefix)
}

// branchTips returns the commit of each branch of the repository at repoPath.
func branchTips(ctx context.Context, repoPath string) (map[string]string, error) {
	out, stderr, err := git.NewCommand(ctx, "for-each-ref", "--format=%(objectname) %(refname)").AddDynamicArguments(git.BranchPrefix).
		RunStdString(&git.RunOpts{Dir: repoPath})
	if err != nil {
		return nil, git.ConcatenateError(err, stderr)
	}
	tips := map[string]string{}
	for line := range strings.Lines(out) {
		if id, ref, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			tips[strings.TrimPrefix(ref, git.BranchPrefix)] = id
		}
	}
	return tips, nil
}

// syncPulls runs what a push of each branch the restore moved runs for the pull requests of the repository: their
// heads, head commits, merge bases and divergence follow, and approvals of a head that is gone become stale, so a
// merge needs a new approval; the open pull requests from or into a branch the restore removed are closed. It runs in
// the background once the restore released the repository's write lock.
func syncPulls(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, before map[string]string) error {
	after, err := branchTips(ctx, repo.RepoPath())
	if err != nil {
		return err
	}
	empty := git.ObjectFormatFromName(repo.ObjectFormatName).EmptyObjectID().String()
	for _, branch := range slices.Sorted(maps.Keys(after)) {
		old, ok := before[branch]
		if !ok {
			old = empty
		}
		if old != after[branch] {
			pull_service.AddTestPullRequestTask(ctx, doer, repo.ID, branch, true, old, after[branch], time.Now().UnixNano())
		}
	}
	var gone []string
	for _, branch := range slices.Sorted(maps.Keys(before)) {
		if _, ok := after[branch]; !ok {
			gone = append(gone, branch)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	// as a push that deletes a branch: its open pull requests (from it or into it) are closed. In the background, so
	// that the notifiers don't run while the restore holds the write lock.
	bg := audit_model.WithActor(graceful.GetManager().ShutdownContext(), audit_model.ActorFromContext(ctx))
	bg, _, finished := process.GetManager().AddContext(bg, fmt.Sprintf("restore: close pull requests of pruned branches [repo_id: %d]", repo.ID))
	go func() {
		defer finished()
		for _, branch := range gone {
			if err := pull_service.CloseBranchPulls(bg, doer, repo.ID, branch); err != nil {
				log.Error("restore: close pull requests of pruned branch %q of repo %d: %v", branch, repo.ID, err)
			}
		}
	}()
	return nil
}

// writePullRefs sets each ref (refs/pull/<n>/head) of the repository at repoPath to its value in the copy at src
// (forced), and refs/pull-requests/<n>/from next to it. Other pull request refs are left as they are.
func writePullRefs(ctx context.Context, repoPath, src string, refs []string) error {
	for chunk := range slices.Chunk(refs, 500) {
		cmd := git.NewCommand(ctx, "fetch", "--atomic", "--no-tags", "--no-write-fetch-head", "--force").AddDynamicArguments(src)
		for _, ref := range chunk {
			cmd.AddDynamicArguments("+" + ref + ":" + ref)
		}
		if _, stderr, err := cmd.RunStdString(&git.RunOpts{Dir: repoPath}); err != nil {
			return fmt.Errorf("restore the pull request refs: %w", git.ConcatenateError(err, stderr))
		}
	}
	for _, ref := range refs {
		index, _ := pullRefIndex(ref)
		if err := git.LinkPullRequestRef(ctx, repoPath, index); err != nil {
			return err
		}
	}
	return nil
}
