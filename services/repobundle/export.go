// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package repobundle writes per-repository backups as git bundles (a weekly full one, then daily incremental ones
// with the previous bundle's tips as prerequisites) to the backups storage, and restores a repository from them.
package repobundle

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ErrBusy is returned for a repository that is being moved to another storage location: it is skipped and the next
// run (every hour) tries again.
var ErrBusy = errors.New("the repository is being moved")

// Store is the storage target every bundle is written to, read from and deleted from: the [backups] storage. It is
// the one place to point bundle writing at another store (an off-cluster copy).
var Store = func() storage.ObjectStorage { return storage.Backups }

// ErrNotDue is returned by Export when no bundle of the repository is due: the last one is recent enough, or nothing
// changed since.
var ErrNotDue = errors.New("no bundle is due")

// Run writes the bundles that are due and deletes the chains past the retention.
func Run(ctx context.Context) error {
	if !setting.Backups.Enabled {
		return nil
	}
	cond := builder.Gt{"id": 0}.And(builder.Eq{"is_empty": false, "status": repo_model.RepositoryReady})
	if err := db.Iterate(ctx, cond, func(ctx context.Context, repo *repo_model.Repository) error {
		if ctx.Err() != nil {
			return db.ErrCancelledf("before the bundle of %s", repo.FullName())
		}
		if _, err := Export(ctx, repo); err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrNotDue) {
			log.Error("Bundle of repository %d: %v", repo.ID, err) // the next run tries again
		}
		return nil
	}); err != nil {
		return err
	}
	if err := queueMissingCopies(ctx); err != nil {
		return err
	}
	return DeleteExpired(ctx)
}

// Export writes the bundle of repo that is due: a full one when its chain is older than [backups] FULL_INTERVAL, an
// incremental one when the last bundle is older than INCREMENTAL_INTERVAL and a ref changed since. It returns
// ErrNotDue when none is.
func Export(ctx context.Context, repo *repo_model.Repository) (*repo_model.RepoBundle, error) {
	// held until the row is written: a purge waits for it, so it never misses a bundle being written
	ctx, release, err := globallock.Lock(ctx, LockKey(repo.ID))
	if err != nil {
		return nil, err
	}
	defer release()
	if moving, err := repo_model.HasActiveRepoMove(ctx, repo.ID); err != nil {
		return nil, err
	} else if moving {
		return nil, ErrBusy
	}
	last, err := repo_model.GetLatestRepoBundle(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	now := timeutil.TimeStampNow()
	full := last == nil || last.ObjectFormat != repo.ObjectFormatName
	if !full {
		chainStart := last
		if !last.IsFull() {
			if chainStart, err = repo_model.GetRepoBundle(ctx, last.FullID); err != nil {
				return nil, err
			}
		}
		full = now.AsTime().Sub(chainStart.CreatedUnix.AsTime()) >= setting.Backups.FullInterval
		if !full && now.AsTime().Sub(last.CreatedUnix.AsTime()) < setting.Backups.IncrementalInterval {
			return nil, ErrNotDue
		}
	}

	repoPath := repo.RepoPath()
	refs, err := readRefs(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 || !full && maps.Equal(refs, last.Refs) {
		return nil, ErrNotDue // unchanged: the last bundle is this point too
	}

	b := &repo_model.RepoBundle{
		RepoID: repo.ID, RepoName: repo.FullName(), OwnerID: repo.OwnerID, GroupID: repo.GroupID, ObjectFormat: repo.ObjectFormatName,
		DefaultBranch: repo.DefaultBranch, Refs: refs, CreatedUnix: now,
	}
	var exclude []string
	if !full {
		b.FullID = last.ChainID()
		if exclude, err = existingObjects(ctx, repoPath, slices.Collect(maps.Values(last.Refs))); err != nil {
			return nil, err
		}
	}

	tmp, err := repo_module.CreateTemporaryPath("bundle")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := repo_module.RemoveTemporaryPath(tmp); err != nil {
			log.Error("RemoveTemporaryPath: %v", err)
		}
	}()
	file := filepath.Join(tmp, "repo.bundle")
	empty, err := createBundle(ctx, repoPath, file, refs, exclude)
	if err != nil {
		return nil, err
	}
	if err := settleRefs(ctx, repoPath, file, empty, refs, exclude); err != nil {
		return nil, err
	}
	if !empty { // no new object (a branch created at a known commit): only the refs are recorded
		b.Path = fmt.Sprintf("%d/%d-%s.bundle", repo.ID, now, util.CryptoRandomString(util.RandomStringLow))
		if b.SHA256, b.Size, err = upload(file, b.Path); err != nil {
			return nil, err
		}
	}
	if err := repo_model.InsertRepoBundle(ctx, b); err != nil {
		if b.Path != "" {
			if derr := Store().Delete(b.Path); derr != nil {
				log.Error("Removing bundle file %s of repository %d without a row: %v", b.Path, repo.ID, derr)
			}
		}
		return nil, err
	}
	queueCopy(b)
	return b, nil
}

// readRefs returns the branch and tag tips of the repository at repoPath.
func readRefs(ctx context.Context, repoPath string) (map[string]string, error) {
	stdout, _, err := git.NewCommand(ctx, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", "refs/tags/").
		RunStdString(&git.RunOpts{Dir: repoPath})
	if err != nil {
		return nil, err
	}
	refs := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		if sha, ref, ok := strings.Cut(line, " "); ok {
			refs[ref] = sha
		}
	}
	return refs, nil
}

// existingObjects returns the objects of ids the repository still has: a tip of the previous bundle that was deleted
// and pruned since is no longer one the bundle can exclude (the restore has it from the earlier bundles anyway).
func existingObjects(ctx context.Context, repoPath string, ids []string) ([]string, error) {
	slices.Sort(ids)
	ids = slices.Compact(ids)
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	if err := git.NewCommand(ctx, "cat-file", "--batch-check=%(objectname)").Run(&git.RunOpts{
		Dir: repoPath, Stdin: strings.NewReader(strings.Join(ids, "\n") + "\n"), Stdout: stdout, Stderr: stderr,
	}); err != nil {
		return nil, git.ConcatenateError(err, stderr.String())
	}
	var found []string
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		if line := scanner.Text(); !strings.HasSuffix(line, " missing") {
			found = append(found, line)
		}
	}
	return found, scanner.Err()
}

// createBundle writes the refs to file, without the objects reachable from exclude (an incremental bundle names them
// as prerequisites). empty reports that there was nothing new to write.
func createBundle(ctx context.Context, repoPath, file string, refs map[string]string, exclude []string) (empty bool, err error) {
	var revs strings.Builder
	for _, ref := range slices.Sorted(maps.Keys(refs)) {
		revs.WriteString(ref + "\n")
	}
	for _, id := range exclude {
		revs.WriteString("^" + id + "\n")
	}
	stderr := new(bytes.Buffer)
	err = git.NewCommand(ctx, "bundle", "create", "--quiet").AddDynamicArguments(file).AddArguments("--stdin").
		Run(&git.RunOpts{Dir: repoPath, Stdin: strings.NewReader(revs.String()), Stderr: stderr})
	if err == nil {
		return false, nil
	}
	if len(exclude) > 0 && strings.Contains(stderr.String(), "Refusing to create empty bundle") {
		return true, nil
	}
	return false, git.ConcatenateError(err, stderr.String())
}

// settleRefs makes refs the tips the bundle holds: a ref can move between reading the refs and writing the bundle
// (git resolves the names again), so the header's tips replace the ones read. A ref the header leaves out must be
// reachable from exclude (the earlier bundles); else it moved meanwhile to a commit in no bundle, and the bundle is
// refused (the next run writes it).
func settleRefs(ctx context.Context, repoPath, file string, empty bool, refs map[string]string, exclude []string) error {
	listed := map[string]bool{}
	if !empty {
		stdout, stderr, err := git.NewCommand(ctx, "bundle", "list-heads").AddDynamicArguments(file).RunStdString(&git.RunOpts{Dir: repoPath})
		if err != nil {
			return git.ConcatenateError(err, stderr)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
			if sha, ref, ok := strings.Cut(line, " "); ok {
				refs[ref], listed[ref] = sha, true
			}
		}
	}
	var revs strings.Builder
	for ref, sha := range refs {
		if !listed[ref] {
			revs.WriteString(sha + "\n")
		}
	}
	if revs.Len() == 0 {
		return nil
	}
	if len(exclude) == 0 {
		return errors.New("a ref moved while the bundle was written")
	}
	for _, id := range exclude {
		revs.WriteString("^" + id + "\n")
	}
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	if err := git.NewCommand(ctx, "rev-list", "-n1", "--stdin").Run(&git.RunOpts{
		Dir: repoPath, Stdin: strings.NewReader(revs.String()), Stdout: stdout, Stderr: stderr,
	}); err != nil {
		return git.ConcatenateError(err, stderr.String())
	}
	if stdout.Len() > 0 {
		return errors.New("a ref moved while the bundle was written")
	}
	return nil
}

// upload saves file in the bundle store and returns its checksum and size.
func upload(file, path string) (string, int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	if _, err := Store().Save(path, io.TeeReader(f, h), fi.Size()); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), fi.Size(), nil
}

// DeleteExpired deletes the chains none of whose bundles is younger than [backups] RETENTION_WEEKS and that a newer
// chain replaced (or whose repository is gone): their files, then their rows. With an off-cluster copy the rows stay
// until the copies are past [backups_offcluster] RETENTION_WEEKS and their immutability.
func DeleteExpired(ctx context.Context) error {
	cutoff := timeutil.TimeStampNow().AddDuration(-time.Duration(setting.Backups.RetentionWeeks) * 7 * 24 * time.Hour)
	fulls, err := repo_model.FindExpiredRepoBundleChains(ctx, cutoff)
	if err != nil {
		return err
	}
	for _, full := range fulls {
		if err := deleteChain(ctx, full); err != nil {
			return err
		}
	}
	return deleteExpiredOffCluster(ctx)
}

func deleteChain(ctx context.Context, full *repo_model.RepoBundle) error {
	if OffClusterStore() == nil {
		if err := deleteChainFiles(ctx, full, Store()); err != nil {
			return err
		}
		return repo_model.DeleteRepoBundleChain(ctx, full.ID)
	}
	// with an off-cluster copy, the rows stay until the copies expire, and the local files go only once every file
	// of the chain is copied
	chain, err := chainOf(ctx, full)
	if err != nil {
		return err
	}
	for _, b := range chain {
		if b.Path != "" && b.OffClusterUnix == 0 {
			log.Warn("Bundle chain %d of repository %d is past the local retention but bundle %d isn't copied off-cluster yet: it is kept", full.ID, full.RepoID, b.ID)
			return nil
		}
	}
	if err := deleteChainFiles(ctx, full, Store()); err != nil {
		return err
	}
	return repo_model.MarkRepoBundleChainLocalGone(ctx, full.ID)
}

func chainOf(ctx context.Context, full *repo_model.RepoBundle) ([]*repo_model.RepoBundle, error) {
	bundles, err := repo_model.FindRepoBundles(ctx, full.RepoID)
	return slices.DeleteFunc(bundles, func(b *repo_model.RepoBundle) bool { return b.ChainID() != full.ID }), err
}

// deleteChainFiles deletes the files of a chain from store; its rows stay.
func deleteChainFiles(ctx context.Context, full *repo_model.RepoBundle, store storage.ObjectStorage) error {
	chain, err := chainOf(ctx, full)
	if err != nil {
		return err
	}
	for _, b := range chain {
		if b.Path == "" {
			continue
		}
		if err := store.Delete(b.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete bundle %d: %w", b.ID, err) // its rows stay, the next run tries again
		}
	}
	return nil
}

// LockKey is the global lock a repository's bundle is written under, from reading the last bundle to writing the
// row.
func LockKey(repoID int64) string {
	return fmt.Sprintf("repo_bundle_%d", repoID)
}

// ErrOffClusterHeld is returned by DeleteBundles for a bundle whose off-cluster copy can't be deleted yet: an
// immutability policy holds it, or [backups_offcluster] is off.
type ErrOffClusterHeld struct {
	Until timeutil.TimeStamp // when the policy ends; 0 if the store is off
}

func (e ErrOffClusterHeld) Error() string {
	if e.Until == 0 {
		return "bundles were copied off-cluster, but [backups_offcluster] is off"
	}
	return "an off-cluster bundle copy is held by its immutability policy until " + e.Until.AsTime().UTC().Format(time.RFC3339)
}

// DeleteBundles deletes bundles, off-cluster copy (all its blob versions), file, then row, newest first, and returns
// how many rows it deleted. It stops at the first file or copy it can't delete; that bundle keeps its row, and so do
// the older ones, so what stays is the start of a chain. A copy that can't be deleted yet (ErrOffClusterHeld) still
// has the local files of that bundle and the older ones deleted (their rows are marked local_gone).
func DeleteBundles(ctx context.Context, bundles []*repo_model.RepoBundle) (int, error) {
	bundles = slices.Clone(bundles)
	slices.SortFunc(bundles, func(a, b *repo_model.RepoBundle) int { return cmp.Compare(b.ID, a.ID) })
	off, now := OffClusterStore(), timeutil.TimeStampNow()
	var held *ErrOffClusterHeld
	deleted := 0
	for _, b := range bundles {
		if held == nil && b.OffClusterUnix != 0 {
			switch {
			case off == nil:
				held = &ErrOffClusterHeld{}
			case off.Immutable() && b.OffClusterUntil > now:
				held = &ErrOffClusterHeld{Until: b.OffClusterUntil}
			default:
				if err := off.DeleteAllVersions(ctx, b.Path); err != nil {
					return deleted, fmt.Errorf("delete the off-cluster copy of bundle %d: %w", b.ID, err)
				}
			}
		}
		if held != nil && off != nil && b.OffClusterUnix != 0 && b.OffClusterUntil > held.Until {
			held.Until = b.OffClusterUntil // the last copy's end, when a new run can delete them all
		}
		if b.Path != "" {
			if err := Store().Delete(b.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return deleted, fmt.Errorf("delete bundle %d: %w", b.ID, err)
			}
		}
		if held != nil {
			if err := repo_model.SetRepoBundleLocalGone(ctx, b.ID); err != nil {
				return deleted, err
			}
			continue
		}
		if _, err := db.DeleteByID[repo_model.RepoBundle](ctx, b.ID); err != nil {
			return deleted, err
		}
		deleted++
	}
	if held != nil {
		return deleted, *held
	}
	return deleted, nil
}
