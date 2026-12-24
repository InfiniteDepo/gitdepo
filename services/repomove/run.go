// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repomove

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	pull_service "forgejo.org/services/pull"
	repo_service "forgejo.org/services/repository"
	shared_automerge "forgejo.org/services/shared/automerge"
	shared_mergequeue "forgejo.org/services/shared/mergequeue"
)

// Steps a move reports to AfterStep.
const (
	StepTarget     = "target"      // the target exists (created, or made writable for a rollback)
	StepFetched    = "fetched"     // a fetch round into the target finished
	StepReadOnly   = "read_only"   // cutover: the source no longer takes writes
	StepFinalFetch = "final_fetch" // cutover: the last fetch, the symbolic refs and the files git doesn't fetch
	StepVerified   = "verified"    // cutover: refs compared, connectivity checked
	StepKept       = "kept"        // cutover: a legacy source was moved to where its old copy is kept
	StepSwitched   = "switched"    // the repository's location was switched (the move is done)
	StepResumed    = "resumed"     // a move resumed in its copy or cutover: the source takes writes again
)

// AfterStep, when set, is called after each step of a move; an error it returns stops the move right there, as if its
// process died. Tests use it to stop and resume a move at each step.
var AfterStep func(m *repo_model.RepoMove, step string) error

var errStopped = errors.New("stopped by AfterStep")

func after(m *repo_model.RepoMove, step string) error {
	if AfterStep == nil {
		return nil
	}
	if err := AfterStep(m, step); err != nil {
		return fmt.Errorf("%w: %w", errStopped, err)
	}
	return nil
}

const (
	// maxRounds bounds the fetches before a cutover: a repository that changes all the time is switched anyway, its
	// final fetch just takes longer.
	maxRounds = 5
	// drainTimeout is how long a cutover waits for the changes of git data that run (a push, a merge) to finish. It
	// gives up after it, lets the waiting changes go on and tries again later, so no change waits much longer.
	drainTimeout = 20 * time.Second
	// cutoverRetryDelay is the pause after a cutover that gave up.
	cutoverRetryDelay = 10 * time.Second
	// maxCutoverTries bounds the cutovers that give up before the move fails.
	maxCutoverTries = 30
)

// errCopyReleased is a rollback whose old copy the cleanup released before the switch.
var errCopyReleased = errors.New("the old copy is no longer retained")

// errDrain is a cutover that gave up waiting for the changes that ran.
var errDrain = errors.New("changes of the repository's git data kept running")

// Run runs move id to its end, from whatever state it is in: a move resumes after a crash or a restart. Another
// instance running the same move makes it return at once.
func Run(ctx context.Context, id int64) error {
	ok, held, release, err := globallock.TryLock(ctx, "repo_move_"+strconv.FormatInt(id, 10))
	if err != nil || !ok {
		return err
	}
	defer release()
	ctx = systemCtx(held)

	if err := resume(ctx, id); err != nil {
		return err
	}
	for tries := 0; ; {
		m, err := repo_model.GetRepoMoveByID(ctx, id)
		if err != nil {
			return err
		}
		from := m.State
		switch m.State {
		case repo_model.RepoMoveQueued:
			err = startCopy(ctx, m)
		case repo_model.RepoMoveCopying:
			err = copyRounds(ctx, m)
			if err == nil {
				m.State = repo_model.RepoMoveCutover
				err = repo_model.UpdateRepoMove(ctx, m, []string{repo_model.RepoMoveCopying})
			}
		case repo_model.RepoMoveCutover:
			err = cutover(ctx, m)
			if err == nil {
				wakeMerges(ctx, m) // after the cutover released the repository's locks
			}
			if errors.Is(err, errDrain) && tries < maxCutoverTries {
				tries++
				m.State = repo_model.RepoMoveCopying
				if err = repo_model.UpdateRepoMove(ctx, m, []string{repo_model.RepoMoveCutover}); err == nil {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(cutoverRetryDelay):
					}
				}
			}
		case repo_model.RepoMoveCancelling:
			return stop(ctx, m, repo_model.RepoMoveCancelled, "")
		default:
			return nil // ended
		}
		switch {
		case err == nil:
			continue // the next state
		case errors.Is(err, repo_model.ErrRepoMoveStateChanged):
			// the state someone else set (a cancel); a change of another row must not make the step run again forever
			if cur, getErr := repo_model.GetRepoMoveByID(ctx, id); getErr != nil || cur.State == from {
				return errors.Join(err, getErr)
			}
			continue
		case errors.Is(err, errStopped), repostorage.IsErrShareNotReady(err), ctx.Err() != nil:
			return err // as if the process died: the move resumes from its state (once its target share is ready)
		default:
			log.Error("Repository move %d failed: %v", m.ID, err)
			m.State = from // a step may have set the next state in memory before it failed
			if m.State == repo_model.RepoMoveCutover || m.State == repo_model.RepoMoveCopying {
				return stop(ctx, m, repo_model.RepoMoveFailed, err.Error())
			}
			return err
		}
	}
}

// resume undoes what a process that died in a copy or a cutover left: a legacy source set aside is put back, and the
// source takes writes again until the next cutover (it waits for them, they don't wait for its retries).
func resume(ctx context.Context, id int64) error {
	m, err := repo_model.GetRepoMoveByID(ctx, id)
	if err != nil {
		return err
	}
	if m.State != repo_model.RepoMoveCopying && m.State != repo_model.RepoMoveCutover {
		return nil
	}
	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, m.RepoID)
	if err != nil {
		return err
	}
	src := repo.RepoPath()
	if repo.IsLegacyStorage() {
		if err := restoreKept(m, src); err != nil {
			return err
		}
	}
	if err := makeWritable(src); err != nil {
		return err
	}
	if err := makeWritable(repo.WikiPath()); err != nil {
		return err
	}
	return after(m, StepResumed)
}

// stop ends a move before its switch: the source is left as it is (writable), the target removed. A rollback's target
// is the kept old copy of the move it reverses: it is made read-only again instead.
func stop(ctx context.Context, m *repo_model.RepoMove, state, reason string) error {
	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, m.RepoID)
	if err != nil && !repo_model.IsErrRepoNotExist(err) {
		return err
	}
	if repo != nil {
		// the location may differ from the recorded source for a legacy repository renamed meanwhile
		if err := makeWritable(repo.RepoPath()); err != nil {
			return err
		}
		if err := makeWritable(repo.WikiPath()); err != nil {
			return err
		}
	}
	if m.RollbackOf != 0 {
		reversed, err := repo_model.GetRepoMoveByID(ctx, m.RollbackOf)
		if err != nil {
			return err
		}
		switch kept := keptPath(reversed); {
		case reversed.State != repo_model.RepoMoveDone || reversed.RetainUntil == 0:
			// the cleanup released the old copy meanwhile: nothing keeps it any more
			for _, p := range []string{m.TargetPath(), repostorage.WikiPath(m.TargetPath()), kept, repostorage.WikiPath(kept)} {
				if err = removeCopy(p); err != nil {
					break
				}
			}
		case kept != m.TargetPath():
			err = keep(m.TargetPath(), kept)
		default:
			err = keep(kept, kept) // only made read-only again
		}
		if err != nil {
			return err
		}
	} else {
		for _, p := range []string{m.TargetPath(), repostorage.WikiPath(m.TargetPath())} {
			if err := removeCopy(p); err != nil {
				return err
			}
		}
	}
	from := m.State
	m.State, m.Error, m.Finished = state, reason, timeutil.TimeStampNow()
	defer wakeMerges(ctx, m)
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.UpdateRepoMove(ctx, m, []string{from}, "error", "finished"); err != nil {
			return err
		}
		if repo == nil {
			return nil
		}
		action := "repo.storage.move_cancelled"
		if state == repo_model.RepoMoveFailed {
			action = "repo.storage.move_failed"
		}
		return record(ctx, action, repo, m, nil)
	})
}

// startCopy moves a queued move on to copying. A project's move (queued by its move to another organization) ends as
// cancelled instead when it no longer fits: the repository left the project, went to the trash or to another share, or
// the project went elsewhere meanwhile. The repository row stays locked until the move copies, so a root move, a
// transfer or the trash runs before (and is seen here) or after (and finds the move running).
func startCopy(ctx context.Context, m *repo_model.RepoMove) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if m.GroupID != 0 {
			if _, err := db.Exec(ctx, "UPDATE repository SET id = id WHERE id = ?", m.RepoID); err != nil {
				return err
			}
			repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, m.RepoID)
			reason := "the repository was deleted"
			if repo_model.IsErrRepoNotExist(err) {
				repo = nil
			} else if err != nil {
				return err
			} else if reason, err = projectMoveStale(ctx, m, repo); err != nil {
				return err
			}
			if reason != "" {
				m.State, m.Error, m.Finished = repo_model.RepoMoveCancelled, reason, timeutil.TimeStampNow()
				if err := repo_model.UpdateRepoMove(ctx, m, []string{repo_model.RepoMoveQueued}, "error", "finished"); err != nil {
					return err
				}
				if repo == nil {
					return nil
				}
				return record(ctx, "repo.storage.move_cancelled", repo, m, map[string]any{"reason": reason})
			}
		}
		m.State = repo_model.RepoMoveCopying
		return repo_model.UpdateRepoMove(ctx, m, []string{repo_model.RepoMoveQueued})
	})
}

// projectMoveStale says why a project's move of repo no longer fits, "" while it does.
func projectMoveStale(ctx context.Context, m *repo_model.RepoMove, repo *repo_model.Repository) (string, error) {
	switch {
	case repo.IsTrashed():
		return "the repository is in the trash", nil
	case repo.GroupID != m.GroupID:
		return "the repository left the project", nil
	case repo.StorageShare != m.SourceShare:
		return "the repository is on another share", nil
	}
	group, err := repo_model.GetRepoGroupByIDAnyOwner(ctx, m.GroupID)
	if errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		return "the project was deleted", nil
	} else if err != nil {
		return "", err
	}
	if group.OwnerID != repo.OwnerID || group.StorageShare() != m.TargetShare {
		return "the project moved elsewhere", nil
	}
	return "", nil
}

// copyRounds fills the target with fetches from the source until one finds nothing new, without any lock: git objects
// never change once written, so users keep pushing meanwhile.
func copyRounds(ctx context.Context, m *repo_model.RepoMove) error {
	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, m.RepoID)
	if err != nil {
		return err
	}
	if err := prepareTarget(ctx, m, repo); err != nil {
		return fmt.Errorf("prepare the target: %w", err)
	}
	if err := after(m, StepTarget); err != nil {
		return err
	}
	for range maxRounds {
		// a legacy repository renamed meanwhile is copied from its new path
		repo, err = repo_model.GetRepositoryByIDIncludingTrashed(ctx, m.RepoID)
		if err != nil {
			return err
		}
		same, err := fetchAll(ctx, repo.RepoPath(), m.TargetPath(), repo.ObjectFormatName)
		if err != nil {
			return err
		}
		m.Rounds++
		// only for the progress: a failure to measure keeps the last value
		if n, err := copiedBytes(m); err != nil {
			log.Warn("Repository move %d: measure the copy: %v", m.ID, err)
		} else {
			m.BytesCopied = n
		}
		if err := repo_model.UpdateRepoMove(ctx, m, []string{repo_model.RepoMoveCopying}, "rounds", "bytes_copied"); err != nil {
			return err
		}
		if err := after(m, StepFetched); err != nil {
			return err
		}
		if same {
			break
		}
	}
	return nil
}

// copiedBytes measures the target of m with its wiki, for the move's progress.
func copiedBytes(m *repo_model.RepoMove) (int64, error) {
	size, err := repo_module.GetDirectorySize(m.TargetPath())
	if err != nil {
		return 0, err
	}
	wiki, err := repo_module.GetDirectorySize(repostorage.WikiPath(m.TargetPath()))
	return size + wiki, err
}

// prepareTarget creates the target, or makes a rollback's target (the kept old copy) writable.
func prepareTarget(ctx context.Context, m *repo_model.RepoMove, repo *repo_model.Repository) error {
	target := m.TargetPath()
	if m.RollbackOf != 0 {
		reversed, err := repo_model.GetRepoMoveByID(ctx, m.RollbackOf)
		if err != nil {
			return err
		}
		if kept := keptPath(reversed); kept != target {
			if _, err := os.Lstat(target); os.IsNotExist(err) {
				if err := keep(kept, target); err != nil {
					return err
				}
			}
		}
		if err := makeWritable(target); err != nil {
			return err
		}
		return makeWritable(repostorage.WikiPath(target))
	}
	if m.TargetShare != repostorage.LegacyShare {
		if err := repostorage.GetProvider().CreateShare(ctx, m.TargetShare); err != nil {
			return err
		}
	}
	if _, err := os.Stat(target); err == nil {
		return nil // made by a run that stopped
	}
	if err := git.InitRepository(ctx, target, true, repo.ObjectFormatName); err != nil {
		return err
	}
	if _, err := os.Stat(repo.WikiPath()); err == nil {
		return git.InitRepository(ctx, repostorage.WikiPath(target), true, repo.ObjectFormatName)
	}
	return nil
}

// fetchAll fetches every ref of the source repository and of its wiki into the target, removing the refs the source
// no longer has, and reports whether the fetch found the target already equal.
func fetchAll(ctx context.Context, src, dst, objectFormat string) (same bool, err error) {
	same = true
	for _, p := range [][2]string{{src, dst}, {repostorage.WikiPath(src), repostorage.WikiPath(dst)}} {
		if _, err := os.Stat(p[0]); os.IsNotExist(err) {
			continue // no wiki
		}
		if _, err := os.Stat(p[1]); os.IsNotExist(err) {
			if err := git.InitRepository(ctx, p[1], true, objectFormat); err != nil { // a wiki created meanwhile
				return false, err
			}
			same = false
		}
		before, err := refList(ctx, p[1], false)
		if err != nil {
			return false, err
		}
		// pull request aliases (refs/pull-requests/<n>/from) are symbolic refs: fetch would turn them into plain
		// ones, so the cutover copies them as they are
		if _, stderr, err := git.NewCommand(ctx, "-c", "gc.auto=0", "fetch", "--quiet", "--prune", "--no-write-fetch-head", "--update-head-ok").
			AddDynamicArguments(p[0], "+refs/*:refs/*", "^"+git.PullRequestsPrefix+"*").RunStdString(&git.RunOpts{Dir: p[1]}); err != nil {
			log.Error("Repository move: fetch into %s: %v: %s", p[1], err, stderr)
			return false, errors.New("fetch into the target failed")
		}
		after, err := refList(ctx, p[1], false)
		if err != nil {
			return false, err
		}
		same = same && before == after
	}
	return same, nil
}

// refList lists the refs of the repository at dir with the target of each symbolic ref, and HEAD when withHead is set.
func refList(ctx context.Context, dir string, withHead bool) (string, error) {
	out, stderr, err := git.NewCommand(ctx, "for-each-ref", "--format=%(refname) %(objectname) %(symref)").RunStdString(&git.RunOpts{Dir: dir})
	if err != nil {
		log.Error("Repository move: list the refs of %s: %v: %s", dir, err, stderr)
		return "", errors.New("listing refs failed")
	}
	if !withHead {
		return out, nil
	}
	head, _, err := git.NewCommand(ctx, "symbolic-ref", "HEAD").RunStdString(&git.RunOpts{Dir: dir})
	if err != nil {
		head = "(detached)"
	}
	return "HEAD " + head + out, nil
}

// cutover switches the repository to the target under its working lock (transfers, renames and project moves wait)
// and its write lock (every change of git data waits): the source is made read-only, fetched once more, the files git
// doesn't fetch are copied, both are compared, and the location is switched in the database.
func cutover(ctx context.Context, m *repo_model.RepoMove) error {
	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, m.RepoID)
	if err != nil {
		return err
	}
	held, unlock, err := repo_service.LockRepoWorking(ctx, repo)
	if err != nil {
		return err
	}
	defer unlock()
	held, release, err := wlock(held, repo_module.WriteLockKey(repo.ID))
	if err != nil {
		return err
	}
	defer release()
	ctx = held

	if repo, err = repo_model.GetRepositoryByIDIncludingTrashed(ctx, m.RepoID); err != nil {
		return err
	}
	if m.TargetShare == repostorage.LegacyShare && m.TargetFolder != repo_model.LegacyStorageFolder(repo.OwnerName, repo.GroupName, repo.Name) {
		return errors.New("the repository was renamed: its legacy folder moved")
	}
	// the source is where the repository is now (a legacy one may have been renamed since the move started)
	m.SourceShare, m.SourceFolder = repo.StorageShare, repo.StorageFolder
	src, dst := m.SourcePath(), m.TargetPath()
	// a run that stopped after setting a legacy source aside, before its switch: put it back
	if err := restoreKept(m, src); err != nil {
		return err
	}

	if err := makeReadOnly(src); err != nil {
		return err
	}
	if err := makeReadOnly(repostorage.WikiPath(src)); err != nil {
		return err
	}
	switched := false
	defer func() {
		if !switched { // the source takes writes again; a crash leaves it read-only until the move resumes
			if err := makeWritable(src); err != nil {
				log.Error("Repository move %d: make the source writable again: %v", m.ID, err)
			}
			if err := makeWritable(repostorage.WikiPath(src)); err != nil {
				log.Error("Repository move %d: make the source wiki writable again: %v", m.ID, err)
			}
		}
	}()
	if err := after(m, StepReadOnly); err != nil {
		return err
	}

	if _, err := fetchAll(ctx, src, dst, repo.ObjectFormatName); err != nil {
		return err
	}
	for _, p := range [][2]string{{src, dst}, {repostorage.WikiPath(src), repostorage.WikiPath(dst)}} {
		if err := copyRest(ctx, p[0], p[1]); err != nil {
			return err
		}
	}
	if err := after(m, StepFinalFetch); err != nil {
		return err
	}

	for _, p := range [][2]string{{src, dst}, {repostorage.WikiPath(src), repostorage.WikiPath(dst)}} {
		if err := verify(ctx, p[0], p[1]); err != nil {
			return err
		}
	}
	if err := after(m, StepVerified); err != nil {
		return err
	}

	// a legacy source goes out of its owner's directory (which a rename of the owner moves) before the switch, so a
	// stop after it leaves either the old location or the switch, never a copy in the way
	if m.SourceShare == repostorage.LegacyShare {
		if err := keep(src, keptPath(m)); err != nil {
			return errors.Join(err, restoreKept(m, src))
		}
		if err := after(m, StepKept); err != nil {
			return err
		}
	}
	err = db.WithTx(ctx, func(ctx context.Context) error {
		n, err := db.GetEngine(ctx).Exec("UPDATE repository SET storage_share = ?, storage_folder = ? WHERE id = ? AND storage_share = ? AND storage_folder = ?",
			m.TargetShare, m.TargetFolder, repo.ID, m.SourceShare, m.SourceFolder)
		if err != nil {
			return err
		}
		if rows, _ := n.RowsAffected(); rows != 1 {
			return errors.New("the repository's location changed meanwhile")
		}
		m.State, m.Finished, m.RetainUntil = repo_model.RepoMoveDone, timeutil.TimeStampNow(), settingRetention()
		if err := repo_model.UpdateRepoMove(ctx, m, []string{repo_model.RepoMoveCutover}, "source_share", "source_folder", "finished", "retain_until"); err != nil {
			return err
		}
		if m.RollbackOf != 0 {
			// only while the cleanup hasn't released the copy switched to
			if err := repo_model.RollBackRepoMove(ctx, m.RollbackOf); errors.Is(err, repo_model.ErrRepoMoveStateChanged) {
				return errCopyReleased // not this move's state: Run must not retry it
			} else if err != nil {
				return err
			}
		}
		if err := record(ctx, "repo.storage.cutover", repo, m, nil); err != nil {
			return err
		}
		return record(ctx, "repo.storage.move_finished", repo, m, map[string]any{"rounds": m.Rounds})
	})
	if err != nil {
		return errors.Join(err, restoreKept(m, src))
	}
	switched = true
	return after(m, StepSwitched)
}

// wakeMerges looks again at the auto merges, merge queues and heads of pull requests from forks of the repository that
// a read-only move m held back, once it ended. It must not run under the repository's locks: with immediate queues
// the merges run right here.
func wakeMerges(ctx context.Context, m *repo_model.RepoMove) {
	if !m.ReadOnly {
		return
	}
	// first the heads of pull requests from forks pushed meanwhile, so an auto merge never merges an old one
	if err := pull_service.RefreshForkHeads(ctx, m.RepoID); err != nil {
		log.Error("Repository move %d: heads of pull requests from forks: %v", m.ID, err)
	}
	ids, err := pull_model.FindAutoMergePullIDsByBaseRepoID(ctx, m.RepoID)
	if err != nil {
		log.Error("Repository move %d: auto merges: %v", m.ID, err)
	}
	for _, id := range ids {
		pr, err := issues_model.GetPullRequestByID(ctx, id)
		if err != nil {
			log.Error("Repository move %d: pull request %d: %v", m.ID, id, err)
			continue
		}
		shared_automerge.StartPRCheckAndAutoMerge(ctx, pr)
	}
	keys, err := pull_model.FindMergeQueueKeysOfRepo(ctx, m.RepoID)
	if err != nil {
		log.Error("Repository move %d: merge queues: %v", m.ID, err)
	}
	for _, k := range keys {
		shared_mergequeue.Trigger(k.RepoID, k.BaseBranch)
	}
}

// keptPath is where the old copy of a done move is kept: a by-id folder stays where it is (renames never move it), a
// legacy one goes to <ROOT>/.repo-moves/<move ID>.git, out of its owner's directory.
func keptPath(m *repo_model.RepoMove) string {
	if m.SourceShare != repostorage.LegacyShare {
		return m.SourcePath()
	}
	return filepath.Join(setting.RepoRootPath, ".repo-moves", strconv.FormatInt(m.ID, 10)+".git")
}

// restoreKept puts back a legacy source at src that a cutover of m set aside (keep) without switching the repository
// to the target; it is a no-op otherwise.
func restoreKept(m *repo_model.RepoMove, src string) error {
	kept := filepath.Join(setting.RepoRootPath, ".repo-moves", strconv.FormatInt(m.ID, 10)+".git")
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		return err
	}
	if _, err := os.Lstat(kept); os.IsNotExist(err) {
		return nil
	}
	if err := keep(kept, src); err != nil {
		return err
	}
	if err := makeWritable(src); err != nil {
		return err
	}
	return makeWritable(repostorage.WikiPath(src))
}

// keep moves a copy and its wiki from one path to another on the same volume.
func keep(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), os.ModePerm); err != nil {
		return err
	}
	for _, p := range [][2]string{{from, to}, {repostorage.WikiPath(from), repostorage.WikiPath(to)}} {
		if _, err := os.Lstat(p[0]); os.IsNotExist(err) {
			continue
		}
		// renaming a directory needs it writable on some systems
		if err := makeWritable(p[0]); err != nil {
			return err
		}
		if err := os.Rename(p[0], p[1]); err != nil {
			return err
		}
		if err := makeReadOnly(p[1]); err != nil {
			return err
		}
	}
	return nil
}

// wlock takes key exclusively, waiting at most drainTimeout (errDrain after it); the hold itself lasts until release.
func wlock(ctx context.Context, key string) (context.Context, globallock.ReleaseFunc, error) {
	lockCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(drainTimeout, cancel)
	held, release, err := globallock.WLock(lockCtx, key)
	if !timer.Stop() { // the wait timed out
		if err == nil {
			release()
		}
		cancel()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, errDrain
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return held, func() {
		release()
		cancel()
	}, nil
}

// copyRest makes the target a copy of what git doesn't fetch: HEAD, the symbolic refs, config, description, hooks,
// info and the daemon export mark.
func copyRest(ctx context.Context, src, dst string) error {
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return removeCopy(dst) // no wiki (any more)
	}
	if err := syncSymrefs(ctx, src, dst); err != nil {
		return err
	}
	for _, name := range []string{"config", "description", "git-daemon-export-ok", "hooks", "info"} {
		if err := util.RemoveAll(filepath.Join(dst, name)); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(src, name)); os.IsNotExist(err) {
			continue
		}
		if err := copyTree(filepath.Join(src, name), filepath.Join(dst, name)); err != nil {
			return err
		}
	}
	if _, stderr, err := git.NewCommand(ctx, "update-server-info").RunStdString(&git.RunOpts{Dir: dst}); err != nil {
		log.Error("Repository move: update-server-info in %s: %v: %s", dst, err, stderr)
		return errors.New("update-server-info failed")
	}
	return nil
}

// syncSymrefs makes HEAD and the symbolic refs of dst those of src.
func syncSymrefs(ctx context.Context, src, dst string) error {
	symrefs := func(dir string) (map[string]string, error) {
		out, _, err := git.NewCommand(ctx, "for-each-ref", "--format=%(refname) %(symref)").RunStdString(&git.RunOpts{Dir: dir})
		if err != nil {
			return nil, errors.New("listing refs failed")
		}
		m := map[string]string{}
		for line := range bytes.Lines([]byte(out)) {
			if name, target, ok := bytes.Cut(bytes.TrimSpace(line), []byte(" ")); ok && len(target) > 0 {
				m[string(name)] = string(target)
			}
		}
		head, _, err := git.NewCommand(ctx, "symbolic-ref", "HEAD").RunStdString(&git.RunOpts{Dir: dir})
		if err == nil {
			m["HEAD"] = string(bytes.TrimSpace([]byte(head)))
		}
		return m, nil
	}
	want, err := symrefs(src)
	if err != nil {
		return err
	}
	have, err := symrefs(dst)
	if err != nil {
		return err
	}
	for name := range have {
		if _, ok := want[name]; !ok && name != "HEAD" {
			if _, _, err := git.NewCommand(ctx, "symbolic-ref", "--delete").AddDynamicArguments(name).RunStdString(&git.RunOpts{Dir: dst}); err != nil {
				return errors.New("removing a symbolic ref failed")
			}
		}
	}
	for name, target := range want {
		if have[name] == target {
			continue
		}
		if name != "HEAD" { // a plain ref of that name (fetch writes the target's value) goes first
			if _, stderr, err := git.NewCommand(ctx, "update-ref", "--no-deref", "-d").AddDynamicArguments(name).RunStdString(&git.RunOpts{Dir: dst}); err != nil {
				log.Error("Repository move: update-ref -d %s in %s: %v: %s", name, dst, err, stderr)
				return errors.New("replacing a ref by a symbolic ref failed")
			}
		}
		if _, stderr, err := git.NewCommand(ctx, "symbolic-ref").AddDynamicArguments(name, target).RunStdString(&git.RunOpts{Dir: dst}); err != nil {
			log.Error("Repository move: symbolic-ref %s in %s: %v: %s", name, dst, err, stderr)
			return errors.New("writing a symbolic ref failed")
		}
	}
	return nil
}

// verify checks that dst has every ref of src with the same value (and the same symbolic refs) and that its history
// is complete.
func verify(ctx context.Context, src, dst string) error {
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return nil
	}
	a, err := refList(ctx, src, true)
	if err != nil {
		return err
	}
	b, err := refList(ctx, dst, true)
	if err != nil {
		return err
	}
	if a != b {
		return errors.New("the refs of the copy differ from the source")
	}
	if _, stderr, err := git.NewCommand(ctx, "fsck", "--connectivity-only", "--no-dangling").RunStdString(&git.RunOpts{Dir: dst}); err != nil {
		log.Error("Repository move: fsck of %s: %v: %s", dst, err, stderr)
		return errors.New("the copy is incomplete (fsck --connectivity-only failed)")
	}
	return nil
}

// copyTree copies a file or directory tree, keeping file modes and symbolic links.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, to)
		case d.IsDir():
			return os.MkdirAll(to, info.Mode().Perm()|0o700)
		default:
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(to, data, info.Mode().Perm()|0o600)
		}
	})
}

// makeReadOnly takes the write permission off every directory of a copy, so nothing can create, replace or remove a
// file in it (git writes refs, objects and config through new files). It does nothing for a missing path. Processes
// running as root ignore it.
func makeReadOnly(dir string) error {
	return chmodDirs(dir, func(m fs.FileMode) fs.FileMode { return m &^ 0o222 })
}

// makeWritable gives the owner write permission on every directory of a copy again.
func makeWritable(dir string) error {
	return chmodDirs(dir, func(m fs.FileMode) fs.FileMode { return m | 0o200 })
}

func chmodDirs(dir string, mode func(fs.FileMode) fs.FileMode) error {
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	var dirs []string
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, p := range dirs {
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if err := os.Chmod(p, mode(info.Mode().Perm())); err != nil {
			return err
		}
	}
	return nil
}

// removeCopy removes a copy, also a read-only one.
func removeCopy(dir string) error {
	if err := makeWritable(dir); err != nil {
		return err
	}
	return util.RemoveAll(dir)
}
