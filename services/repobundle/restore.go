// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repobundle

import (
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
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	repo_service "forgejo.org/services/repository"
)

// RestoreOptions name the point to restore and the repository to restore it into.
type RestoreOptions struct {
	SourceRepoID int64              // the repository the bundles are of (it may be deleted)
	BundleID     int64              // restore to this bundle of SourceRepoID; 0 to use At
	At           timeutil.TimeStamp // restore to the newest bundle written at or before At; 0 for the newest one
	OwnerName    string             // the target: an existing repository without branches and tags, or a new one
	RepoName     string
	Force        bool // replace the branches and tags of a target that has some
}

// ErrNotEmpty is returned for a target that has branches or tags, unless the restore is forced.
var ErrNotEmpty = util.NewInvalidArgumentErrorf("the target repository is not empty")

// ErrCorrupt is returned for a chain with a bundle that doesn't match its checksum or that git refuses: nothing is
// restored then.
type ErrCorrupt struct {
	BundleID int64
	Reason   string
}

func (e ErrCorrupt) Error() string {
	return fmt.Sprintf("bundle %d is corrupt: %s", e.BundleID, e.Reason)
}

// Target returns the bundle opts restore to.
func Target(ctx context.Context, opts RestoreOptions) (*repo_model.RepoBundle, error) {
	if opts.BundleID != 0 {
		b, err := repo_model.GetRepoBundle(ctx, opts.BundleID)
		if err != nil || b.RepoID != opts.SourceRepoID {
			return nil, util.NewNotExistErrorf("repository %d has no bundle %d", opts.SourceRepoID, opts.BundleID)
		}
		return b, nil
	}
	if opts.At == 0 {
		b, err := repo_model.GetLatestRepoBundle(ctx, opts.SourceRepoID)
		if err == nil && b == nil {
			err = util.NewNotExistErrorf("repository %d has no bundle", opts.SourceRepoID)
		}
		return b, err
	}
	return repo_model.GetRepoBundleAt(ctx, opts.SourceRepoID, opts.At)
}

// Restore restores the branches and tags of a repository as they were at a bundle of its chain. Every bundle of the
// chain is checked (checksum, then git bundle verify) and applied to a temporary repository first, so a corrupt chain
// changes nothing; then the target is filled under its write lock. A missing target is created (private), owned by
// opts.OwnerName. Git data only: LFS objects, the wiki, issues and pull requests are not in the bundles.
func Restore(ctx context.Context, doer *user_model.User, opts RestoreOptions) (*repo_model.Repository, *repo_model.RepoBundle, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, nil, util.NewPermissionDeniedErrorf("the instance is in maintenance mode")
	}
	b, err := Target(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	repo, err := repo_model.GetRepositoryByOwnerAndName(ctx, opts.OwnerName, opts.RepoName)
	if err != nil && !repo_model.IsErrRepoNotExist(err) {
		return nil, nil, err
	}
	if repo != nil {
		if err := checkTarget(repo, b); err != nil {
			return nil, nil, err
		}
	}
	tmp, err := repo_module.CreateTemporaryPath("bundle-restore")
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err := repo_module.RemoveTemporaryPath(tmp); err != nil {
			log.Error("RemoveTemporaryPath: %v", err)
		}
	}()
	staging, err := stage(ctx, tmp, b)
	if err != nil {
		return nil, nil, err
	}
	var owner *user_model.User
	if repo == nil {
		if owner, err = user_model.GetUserByName(ctx, opts.OwnerName); err != nil {
			return nil, nil, err
		}
	}
	if repo, err = apply(ctx, doer, repo, owner, nil, opts.RepoName, staging, b, opts.Force); err != nil {
		return nil, nil, err
	}
	return repo, b, nil
}

// stage checks every bundle of b's chain and applies it to a new repository below tmp, whose path it returns.
func stage(ctx context.Context, tmp string, b *repo_model.RepoBundle) (string, error) {
	chain, err := repo_model.GetRepoBundleChain(ctx, b)
	if err != nil {
		return "", err
	}
	staging := filepath.Join(tmp, fmt.Sprintf("repo-%d.git", b.ID))
	return staging, prepare(ctx, tmp, staging, chain, b)
}

// errMoved is returned by apply for a repository that left its project before the write lock was held.
var errMoved = errors.New("the repository moved")

// apply fills repo with the branches and tags at staging (b's point) under its write lock. With a nil repo it creates
// one (private) named name in group (nil for the root) of owner first, and deletes it again when the fill fails. With
// a group, a repository that is no longer in it once the lock is held is left alone (errMoved).
func apply(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, owner *user_model.User, group *repo_model.RepoGroup, name, staging string, b *repo_model.RepoBundle, force bool) (*repo_model.Repository, error) {
	created := repo == nil
	if created {
		var groupID int64
		if group != nil {
			groupID = group.ID
		}
		var err error
		if repo, err = repo_service.CreateRepositoryDirectly(ctx, doer, owner, repo_service.CreateRepoOptions{
			Name: name, GroupID: groupID, IsPrivate: true, DefaultBranch: b.DefaultBranch, ObjectFormatName: b.ObjectFormat,
		}); err != nil {
			return nil, err
		}
	}

	// the working lock first (transfers, renames and project moves wait), then the write lock, as a storage move does
	if err := func() error {
		held, unlock, err := repo_service.LockRepoWorking(ctx, repo)
		if errors.Is(err, repo_service.ErrRepoMoved) && group != nil {
			return errMoved
		} else if err != nil {
			return err
		}
		defer unlock()
		return repo_module.WithWrite(held, repo, func(ctx context.Context) error {
			if group != nil {
				now, err := repo_model.GetRepositoryByID(ctx, repo.ID)
				if repo_model.IsErrRepoNotExist(err) || err == nil && (now.OwnerID != group.OwnerID || now.GroupID != group.ID) {
					return errMoved // also gone to the trash
				} else if err != nil {
					return err
				}
			}
			if err := AfterMoveCheck(ctx, repo); err != nil {
				return err
			}
			return Fill(ctx, doer, repo, staging, b.DefaultBranch, force, "repo.repository.restored_from_bundle", map[string]any{
				"bundle_id": b.ID, "source_repo_id": b.RepoID,
			})
		})
	}(); err != nil {
		if created { // the request may be gone: the cleanup must not stop with it
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer cancel()
			if err := repo_service.DeleteRepositoryDirectly(cleanupCtx, repo.ID, repo_service.DeleteRepositoryOpts{}); err != nil {
				log.Error("Delete repository %d after a failed restore: %v", repo.ID, err)
			}
		}
		return nil, err
	}
	return repo, nil
}

// checkTarget refuses an existing target a restore must not write into: a mirror (its next sync would undo the
// restore), an archived repository, one that isn't ready (being migrated or created), or one of another object format.
func checkTarget(repo *repo_model.Repository, b *repo_model.RepoBundle) error {
	switch {
	case repo.IsMirror:
		return util.NewInvalidArgumentErrorf("the target repository is a mirror")
	case repo.IsArchived:
		return util.NewInvalidArgumentErrorf("the target repository is archived")
	case repo.Status != repo_model.RepositoryReady:
		return util.NewInvalidArgumentErrorf("the target repository is not ready")
	case repo.ObjectFormatName != b.ObjectFormat:
		return util.NewInvalidArgumentErrorf("the target repository uses %s, the bundles %s", repo.ObjectFormatName, b.ObjectFormat)
	}
	return nil
}

// prepare checks every bundle of chain and applies it to a new repository at staging, then sets the refs of b there.
func prepare(ctx context.Context, tmp, staging string, chain []*repo_model.RepoBundle, b *repo_model.RepoBundle) error {
	files := make([]string, len(chain))
	for i, c := range chain {
		if c.Path == "" {
			continue // only refs changed
		}
		files[i] = filepath.Join(tmp, fmt.Sprintf("%d.bundle", c.ID))
		if err := download(c, files[i]); err != nil {
			return err
		}
	}
	if err := git.InitRepository(ctx, staging, true, b.ObjectFormat); err != nil {
		return err
	}
	for i, c := range chain {
		if files[i] == "" {
			continue
		}
		// a bundle's prerequisites are in the earlier ones, so it is verified once they are applied
		for _, sub := range []string{"verify", "unbundle"} {
			if _, stderr, err := git.NewCommand(ctx, "bundle").AddDynamicArguments(sub, files[i]).
				RunStdString(&git.RunOpts{Dir: staging}); err != nil {
				return ErrCorrupt{BundleID: c.ID, Reason: "git bundle " + sub + ": " + strings.TrimSpace(stderr)}
			}
		}
	}
	var updates strings.Builder
	for _, ref := range slices.Sorted(maps.Keys(b.Refs)) {
		fmt.Fprintf(&updates, "update %s %s\n", ref, b.Refs[ref])
	}
	stderr := new(strings.Builder)
	if err := git.NewCommand(ctx, "update-ref", "--stdin").Run(&git.RunOpts{
		Dir: staging, Stdin: strings.NewReader(updates.String()), Stderr: stderr,
	}); err != nil {
		return ErrCorrupt{BundleID: b.ID, Reason: "the chain lacks a ref tip: " + strings.TrimSpace(stderr.String())}
	}
	return nil
}

// download copies a bundle from the bundle store, or from its off-cluster copy when the local file is gone, to file
// and checks its size and checksum.
func download(b *repo_model.RepoBundle, file string) error {
	var obj storage.Object
	err := os.ErrNotExist
	if !b.LocalGone {
		obj, err = Store().Open(b.Path)
	}
	if off := OffClusterStore(); errors.Is(err, os.ErrNotExist) && off != nil && b.OffClusterUnix != 0 {
		log.Info("Bundle %d isn't in the local store: reading its off-cluster copy", b.ID)
		obj, err = off.Open(b.Path)
	}
	if err != nil {
		return fmt.Errorf("open bundle %d: %w", b.ID, err)
	}
	defer obj.Close()
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), obj)
	if err != nil {
		return fmt.Errorf("read bundle %d: %w", b.ID, err)
	}
	if n != b.Size || hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
		return ErrCorrupt{BundleID: b.ID, Reason: "checksum mismatch"}
	}
	return f.Close()
}

// AfterMoveCheck runs in apply right before Fill, with the write lock held; tests use it to fail the restore there.
var AfterMoveCheck = func(context.Context, *repo_model.Repository) error { return nil }

// AfterEmptyCheck runs in Fill right after the target's refs were read, with the write lock held; tests use it to
// change the target at that moment.
var AfterEmptyCheck = func(context.Context, *repo_model.Repository) {}

// Fill replaces the branches and tags of repo with the ones of the git repository at src (a restore's staging
// repository, or a repository in a snapshot), whose default branch was defaultBranch; ctx holds repo's write lock.
// Without force, a repo that has branches or tags is refused (ErrNotEmpty). It records action in the audit log, with
// data plus "forced" and "default_branch".
func Fill(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, src, defaultBranch string, force bool, action string, data map[string]any) error {
	repoPath := repo.RepoPath()
	existing, err := readRefs(ctx, repoPath)
	if err != nil {
		return err
	}
	srcRefs, err := readRefs(ctx, src)
	if err != nil {
		return err
	}
	if len(existing) > 0 && !force {
		return ErrNotEmpty
	}
	AfterEmptyCheck(ctx, repo)
	// the lock is shared, so a push can land after the check: only a forced restore replaces and removes refs;
	// otherwise the fetch is atomic and refuses to move any ref that appeared meanwhile (fast-forwards aside)
	cmd := git.NewCommand(ctx, "fetch", "--atomic", "--no-tags", "--no-write-fetch-head")
	if force {
		cmd.AddArguments("--prune", "--force").AddDynamicArguments(src).AddArguments("+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	} else {
		cmd.AddDynamicArguments(src).AddArguments("refs/heads/*:refs/heads/*", "refs/tags/*:refs/tags/*")
	}
	if _, stderr, err := cmd.RunStdString(&git.RunOpts{Dir: repoPath}); err != nil {
		return git.ConcatenateError(err, stderr)
	}

	gitRepo, err := git.OpenRepository(ctx, repoPath)
	if err != nil {
		return err
	}
	defer gitRepo.Close()
	if _, err := repo_module.SyncRepoBranchesWithRepo(ctx, repo, gitRepo, doer.ID); err != nil {
		return err
	}
	if err := repo_module.SyncReleasesWithTags(ctx, repo, gitRepo); err != nil {
		return err
	}

	branch := defaultBranch
	if _, ok := srcRefs[git.BranchPrefix+branch]; !ok {
		branch = ""
		for _, ref := range slices.Sorted(maps.Keys(srcRefs)) {
			if name, ok := strings.CutPrefix(ref, git.BranchPrefix); ok {
				branch = name
				break
			}
		}
	}
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		data["forced"], data["default_branch"] = len(existing) > 0, branch
		if err := repo_model.RecordRepo(ctx, action, repo, data); err != nil {
			return err
		}
		if branch == "" {
			return nil // tags only
		}
		changed := repo.DefaultBranch != branch
		repo.DefaultBranch, repo.IsEmpty = branch, false
		if err := gitrepo.SetDefaultBranch(ctx, repo, branch); err != nil {
			return err
		}
		if err := repo_model.UpdateRepositoryCols(ctx, repo, "default_branch", "is_empty"); err != nil {
			return err
		}
		if changed {
			return git_model.FollowDefaultBranch(ctx, repo)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := repo_module.UpdateRepoSize(ctx, repo); err != nil {
		log.Error("UpdateRepoSize of %d: %v", repo.ID, err)
	}
	return nil
}

// IsErrCorrupt reports whether err is an ErrCorrupt.
func IsErrCorrupt(err error) bool {
	var corrupt ErrCorrupt
	return errors.As(err, &corrupt)
}
