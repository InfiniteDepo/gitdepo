// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package files

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"forgejo.org/models"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	"forgejo.org/modules/structs"
	asymkey_service "forgejo.org/services/asymkey"
)

// IdentityOptions for a person's identity like an author or committer
type IdentityOptions struct {
	Name  string
	Email string
}

// CommitDateOptions store dates for GIT_AUTHOR_DATE and GIT_COMMITTER_DATE
type CommitDateOptions struct {
	Author    time.Time
	Committer time.Time
}

type ChangeRepoFile struct {
	Operation     string
	TreePath      string
	FromTreePath  string
	ContentReader io.ReadSeeker
	SHA           string
	Options       *RepoFileOptions
}

// ChangeRepoFilesOptions holds the repository files update options
type ChangeRepoFilesOptions struct {
	LastCommitID            string
	OldBranch               string
	NewBranch               string
	Message                 string
	Files                   []*ChangeRepoFile
	Author                  *IdentityOptions
	Committer               *IdentityOptions
	Dates                   *CommitDateOptions
	Signoff                 bool
	ForceOverwriteNewBranch bool
	// BaseCommitID, when set, is the commit OldBranch must point at: the commit gets it as
	// parent and lands only if the branch still points there when it is pushed.
	BaseCommitID string
}

type RepoFileOptions struct {
	treePath     string
	fromTreePath string
	entryMode    git.EntryMode
}

func RepoFileOptionMode(entryMode git.EntryMode) *RepoFileOptions {
	return &RepoFileOptions{
		entryMode: entryMode,
	}
}

// ChangeRepoFiles adds, updates or removes multiple files in the given repository
func ChangeRepoFiles(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, opts *ChangeRepoFilesOptions) (*structs.FilesResponse, error) {
	err := repo.MustNotBeArchived()
	if err != nil {
		return nil, err
	}

	// If no branch name is set, assume default branch
	if opts.OldBranch == "" {
		opts.OldBranch = repo.DefaultBranch
	}
	if opts.NewBranch == "" {
		opts.NewBranch = opts.OldBranch
	}

	gitRepo, closer, err := gitrepo.RepositoryFromContextOrOpen(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer closer.Close()

	// oldBranch must exist for this operation
	if _, err := gitRepo.GetBranch(opts.OldBranch); err != nil && !repo.IsEmpty {
		return nil, err
	}

	var treePaths []string
	for _, file := range opts.Files {
		// If FromTreePath is not set, set it to the opts.TreePath
		if file.TreePath != "" && file.FromTreePath == "" {
			file.FromTreePath = file.TreePath
		}

		// Check that the path given in opts.treePath is valid (not a git path)
		treePath := CleanUploadFileName(file.TreePath)
		if treePath == "" {
			return nil, models.ErrFilenameInvalid{
				Path: file.TreePath,
			}
		}
		// If there is a fromTreePath (we are copying it), also clean it up
		fromTreePath := CleanUploadFileName(file.FromTreePath)
		if fromTreePath == "" && file.FromTreePath != "" {
			return nil, models.ErrFilenameInvalid{
				Path: file.FromTreePath,
			}
		}

		mode := git.EntryModeBlob
		if file.Options != nil && file.Options.entryMode != 0 {
			mode = file.Options.entryMode
		}
		file.Options = &RepoFileOptions{
			treePath:     treePath,
			fromTreePath: fromTreePath,
			entryMode:    mode,
		}
		treePaths = append(treePaths, treePath)
	}
	if err := checkChangeSet(opts.Files); err != nil {
		return nil, err
	}
	if opts.BaseCommitID != "" {
		id, err := git.NewIDFromString(opts.BaseCommitID)
		if err != nil || id.Type().Name() != repo.ObjectFormatName {
			return nil, ErrInvalidBaseCommit{Given: opts.BaseCommitID}
		}
		opts.BaseCommitID = id.String()
	}

	// A NewBranch can be specified for the file to be created/updated in a new branch.
	// Check to make sure the branch does not already exist, otherwise we can't proceed.
	// If we aren't branching to a new branch, make sure user can commit to the given branch
	if opts.NewBranch != opts.OldBranch {
		existingBranch, err := gitRepo.GetBranch(opts.NewBranch)
		if existingBranch != nil && !opts.ForceOverwriteNewBranch {
			return nil, git_model.ErrBranchAlreadyExists{
				BranchName: opts.NewBranch,
			}
		}
		if err != nil && !git.IsErrBranchNotExist(err) {
			return nil, err
		}
	} else if err := VerifyBranchProtection(ctx, repo, doer, opts.OldBranch, treePaths); err != nil {
		return nil, err
	}

	message := strings.TrimSpace(opts.Message)

	author, committer := GetAuthorAndCommitterUsers(opts.Author, opts.Committer, doer)

	t, err := NewTemporaryUploadRepository(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	hasOldBranch := true
	if err := t.Clone(opts.OldBranch, true); err != nil {
		for _, file := range opts.Files {
			if file.Operation == "delete" {
				return nil, err
			}
		}
		if !git.IsErrBranchNotExist(err) || !repo.IsEmpty {
			return nil, err
		}
		if err := t.Init(repo.ObjectFormatName); err != nil {
			return nil, err
		}
		hasOldBranch = false
		opts.LastCommitID = ""
		if opts.BaseCommitID != "" {
			// the branch has no commit yet, so it can't point at the base
			return nil, models.ErrCommitIDDoesNotMatch{GivenCommitID: opts.BaseCommitID}
		}
	}
	if hasOldBranch {
		if err := t.SetDefaultIndex(); err != nil {
			return nil, err
		}
	}

	if err := checkDeletedFilesExist(t, opts.Files); err != nil {
		return nil, err
	}

	if hasOldBranch {
		// Get the current commit of the original branch
		actualBaseCommit, err := t.GetBranchCommit(opts.OldBranch)
		if err != nil {
			return nil, err // Couldn't get a commit for the branch
		}
		if opts.BaseCommitID != "" && opts.BaseCommitID != actualBaseCommit.ID.String() {
			return nil, models.ErrCommitIDDoesNotMatch{GivenCommitID: opts.BaseCommitID, CurrentCommitID: actualBaseCommit.ID.String()}
		}

		var lastKnownCommit git.ObjectID // when nil, the sha provided in the opts.Files must match the current blob-sha
		if opts.OldBranch != opts.NewBranch {
			// when creating a new branch, ignore if a file has been changed in the meantime
			// (such changes will visible when doing the merge)
			lastKnownCommit = actualBaseCommit.ID
		} else if opts.BaseCommitID != "" {
			lastKnownCommit = actualBaseCommit.ID
		} else if opts.LastCommitID != "" {
			lastKnownCommit, err = t.gitRepo.ConvertToGitID(opts.LastCommitID)
			if err != nil {
				return nil, fmt.Errorf("ConvertToSHA1: Invalid last commit ID: %w", err)
			}
		}

		for _, file := range opts.Files {
			if err := handleCheckErrors(file, actualBaseCommit, lastKnownCommit); err != nil {
				return nil, err
			}
		}

		if opts.LastCommitID == "" {
			// needed for t.CommitTree
			opts.LastCommitID = actualBaseCommit.ID.String()
		}
	}

	if err := applyChanges(ctx, t, opts.Files, repo.ID, hasOldBranch); err != nil {
		return nil, err
	}

	// Now write the tree
	treeHash, err := t.WriteTree()
	if err != nil {
		return nil, err
	}

	// Now commit the tree
	var commitHash string
	if opts.Dates != nil {
		commitHash, err = t.CommitTreeWithDate(opts.LastCommitID, author, committer, treeHash, message, opts.Signoff, opts.Dates.Author, opts.Dates.Committer)
	} else {
		commitHash, err = t.CommitTree(opts.LastCommitID, author, committer, treeHash, message, opts.Signoff)
	}
	if err != nil {
		return nil, err
	}

	// Then push this tree to NewBranch. With a base commit the push carries it as the
	// expected old value, so the branch moves only if it still points there.
	lease := ""
	if opts.BaseCommitID != "" && opts.NewBranch == opts.OldBranch {
		lease = git.BranchPrefix + opts.NewBranch + ":" + opts.BaseCommitID
	}
	if err := t.PushWithLease(doer, commitHash, opts.NewBranch, opts.ForceOverwriteNewBranch, lease); err != nil {
		if git.IsErrPushOutOfDate(err) && opts.NewBranch == opts.OldBranch {
			current, _ := gitRepo.GetRefCommitID(git.BranchPrefix + opts.NewBranch)
			return nil, models.ErrCommitIDDoesNotMatch{GivenCommitID: opts.LastCommitID, CurrentCommitID: current}
		}
		if !git.IsErrPushRejected(err) {
			log.Error("%T %v", err, err)
		}
		return nil, err
	}

	commit, err := t.GetCommit(commitHash)
	if err != nil {
		return nil, err
	}

	ref := opts.NewBranch
	if opts.BaseCommitID != "" {
		ref = commitHash // the branch may have moved on since: describe this commit
	}
	filesResponse, err := GetFilesResponseFromCommit(ctx, repo, commit, ref, treePaths)
	if err != nil {
		return nil, err
	}

	if repo.IsEmpty {
		if isEmpty, err := gitRepo.IsEmpty(); err == nil && !isEmpty {
			updated := *repo // the caller's repository stays as it was passed in
			updated.IsEmpty, updated.DefaultBranch = false, opts.NewBranch
			if err := db.WithTx(ctx, func(ctx context.Context) error {
				if err := repo_model.UpdateRepositoryCols(ctx, &repo_model.Repository{ID: repo.ID, IsEmpty: false, DefaultBranch: opts.NewBranch}, "is_empty", "default_branch"); err != nil {
					return err
				}
				return git_model.FollowDefaultBranch(ctx, &updated)
			}); err != nil {
				return nil, fmt.Errorf("update the default branch of %-v: %w", repo, err)
			}
		}
	}

	return filesResponse, nil
}

// handles the check for various issues for ChangeRepoFiles
func handleCheckErrors(file *ChangeRepoFile, actualBaseCommit *git.Commit, lastKnownCommit git.ObjectID) error {
	if file.Operation == "update" || file.Operation == "delete" {
		fromEntry, err := actualBaseCommit.GetTreeEntryByPath(file.Options.fromTreePath)
		if err != nil {
			return err
		}
		if fromEntry.IsDir() {
			return models.ErrRepoFileDoesNotExist{Path: file.Options.fromTreePath}
		}
		if file.SHA != "" {
			// If a SHA was given and the SHA given doesn't match the SHA of the fromTreePath, throw error
			if file.SHA != fromEntry.ID.String() {
				return models.ErrSHADoesNotMatch{
					Path:       file.Options.treePath,
					GivenSHA:   file.SHA,
					CurrentSHA: fromEntry.ID.String(),
				}
			}
		} else if lastKnownCommit != nil {
			if actualBaseCommit.ID.String() != lastKnownCommit.String() {
				// If a lastKnownCommit was given and it doesn't match the actualBaseCommit,
				// check if the file has been changed in between
				if changed, err := actualBaseCommit.FileChangedSinceCommit(file.Options.treePath, lastKnownCommit.String()); err != nil {
					return err
				} else if changed {
					return models.ErrCommitIDDoesNotMatch{
						GivenCommitID:   lastKnownCommit.String(),
						CurrentCommitID: actualBaseCommit.ID.String(),
					}
				}
				// The file wasn't modified, so we are good to update it
			}
		} else {
			// When updating a file, a lastKnownCommit or SHA needs to be given to make sure other commits
			// haven't been made. We throw an error if one wasn't provided.
			return models.ErrSHAOrCommitIDNotProvided{}
		}
		file.Options.entryMode = fromEntry.Mode()
	}
	if file.Operation == "create" || file.Operation == "update" {
		// For the path where this file will be created/updated, we need to make
		// sure no parts of the path are existing files or links except for the last
		// item in the path which is the file name, and that shouldn't exist IF it is
		// a new file OR is being moved to a new path.
		treePathParts := strings.Split(file.Options.treePath, "/")
		subTreePath := ""
		for index, part := range treePathParts {
			subTreePath = path.Join(subTreePath, part)
			entry, err := actualBaseCommit.GetTreeEntryByPath(subTreePath)
			if err != nil {
				if git.IsErrNotExist(err) {
					// Means there is no item with that name, so we're good
					break
				}
				return err
			}
			if index < len(treePathParts)-1 {
				if !entry.IsDir() {
					return models.ErrFilePathInvalid{
						Message: fmt.Sprintf("a file exists where you’re trying to create a subdirectory [path: %s]", subTreePath),
						Path:    subTreePath,
						Name:    part,
						Type:    git.EntryModeBlob,
					}
				}
			} else if entry.IsLink() {
				return models.ErrFilePathInvalid{
					Message: fmt.Sprintf("a symbolic link exists where you’re trying to create a subdirectory [path: %s]", subTreePath),
					Path:    subTreePath,
					Name:    part,
					Type:    git.EntryModeSymlink,
				}
			} else if entry.IsDir() {
				return models.ErrFilePathInvalid{
					Message: fmt.Sprintf("a directory exists where you’re trying to create a file [path: %s]", subTreePath),
					Path:    subTreePath,
					Name:    part,
					Type:    git.EntryModeTree,
				}
			} else if file.Options.fromTreePath != file.Options.treePath || file.Operation == "create" {
				// The entry shouldn't exist if we are creating new file or moving to a new path
				return models.ErrRepoFileAlreadyExists{
					Path: file.Options.treePath,
				}
			}
		}
	}

	return nil
}

// VerifyBranchProtection verify the branch protection for modifying the given treePath on the given branch
func VerifyBranchProtection(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, branchName string, treePaths []string) error {
	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, repo.ID, branchName)
	if err != nil {
		return err
	}
	for _, protectedBranch := range rules {
		if protectedBranch.DefaultBranchProtection && repo.IsEmpty {
			continue // the first commit creates the default branch, as a first push may (pre-receive)
		}
		protectedBranch.Repo = repo
		globUnprotected := protectedBranch.GetUnprotectedFilePatterns()
		globProtected := protectedBranch.GetProtectedFilePatterns()
		canUserPush := protectedBranch.CanUserPush(ctx, doer)
		for _, treePath := range treePaths {
			isUnprotectedFile := false
			if len(globUnprotected) != 0 {
				isUnprotectedFile = protectedBranch.IsUnprotectedFile(globUnprotected, treePath)
			}
			if !canUserPush && !isUnprotectedFile {
				return models.ErrUserCannotCommit{
					UserName: doer.LowerName,
				}
			}
			if protectedBranch.IsProtectedFile(globProtected, treePath) {
				return models.ErrFilePathProtected{
					Path: treePath,
				}
			}
		}
		if protectedBranch.RequireSignedCommits {
			_, _, _, err := asymkey_service.SignCRUDAction(ctx, repo.RepoPath(), doer, repo.RepoPath(), branchName)
			if err != nil {
				if !asymkey_service.IsErrWontSign(err) {
					return err
				}
				return models.ErrUserCannotCommit{
					UserName: doer.LowerName,
				}
			}
		}
	}
	return nil
}
