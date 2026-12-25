// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package snippet creates, edits, reads and deletes snippets and their git repositories.
package snippet

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"forgejo.org/models/db"
	quota_model "forgejo.org/models/quota"
	snippet_model "forgejo.org/models/snippet"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

const (
	// Branch is the branch the web shows and edits.
	Branch    = "main"
	branchRef = "refs/heads/" + Branch
	// MaxTitle is the longest title, in characters.
	MaxTitle = 255
	// maxDiff is the most bytes of a revision's diff that are shown.
	maxDiff = 1 << 20
)

// commitIDPattern is a full commit ID as the edit form carries it ("" for a snippet without a commit).
var commitIDPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})?$`)

// File is one file of a snippet as the web edits it.
type File struct {
	Name    string
	Content string
}

// ErrInvalid is a refused input; its text is a locale key.
type ErrInvalid struct{ Key string }

func (e ErrInvalid) Error() string { return "invalid snippet: " + e.Key }

func (e ErrInvalid) Unwrap() error { return util.ErrInvalidArgument }

// ErrChanged is returned when the snippet changed while it was being edited.
var ErrChanged = errors.New("the snippet changed meanwhile")

// ErrBusy is returned when another write to the snippet's repository held it for longer than lockWait.
var ErrBusy = errors.New("the snippet is busy")

// lockWait is how long LockRepo waits for another write, e.g. a slow push.
var lockWait = 30 * time.Second

// ValidName reports whether name may be a file name of a snippet: one path segment, no control characters.
func ValidName(name string) bool {
	if name == "" || len(name) > 255 || name == "." || name == ".." || strings.EqualFold(name, ".git") ||
		!utf8.ValidString(name) || strings.ContainsAny(name, `/\`) {
		return false
	}
	return !strings.ContainsFunc(name, unicode.IsControl)
}

// Validate checks the title and the files of a snippet.
func Validate(title string, files []File) error {
	if strings.TrimSpace(title) == "" || utf8.RuneCountInString(title) > MaxTitle {
		return ErrInvalid{"snippets.error.title"}
	}
	if len(files) == 0 || len(files) > setting.Snippets.MaxFiles {
		return ErrInvalid{"snippets.error.files"}
	}
	seen := make(map[string]bool, len(files))
	var size int64
	for _, f := range files {
		if !ValidName(f.Name) {
			return ErrInvalid{"snippets.error.file_name"}
		}
		if seen[strings.ToLower(f.Name)] {
			return ErrInvalid{"snippets.error.file_duplicate"}
		}
		seen[strings.ToLower(f.Name)] = true
		size += int64(len(f.Content))
	}
	if size > setting.Snippets.MaxSize {
		return ErrInvalid{"snippets.error.too_large"}
	}
	return nil
}

// checkWrite checks that doer may write to the snippets of owner and that the owner's storage isn't full.
func checkWrite(ctx context.Context, doer, owner *user_model.User) error {
	if ok, err := snippet_model.CanWrite(ctx, owner, doer); err != nil {
		return err
	} else if !ok {
		return util.ErrPermissionDenied
	}
	if ok, err := quota_model.EvaluateForUser(ctx, owner.ID, quota_model.LimitSubjectSizeReposAll); err != nil {
		return err
	} else if !ok {
		return ErrInvalid{"snippets.error.storage_full"}
	}
	return nil
}

// Create creates a snippet of owner with its first commit, by doer, who must be allowed to write there.
func Create(ctx context.Context, doer, owner *user_model.User, s *snippet_model.Snippet, files []File) error {
	if err := checkWrite(ctx, doer, owner); err != nil {
		return err
	}
	if err := Validate(s.Title, files); err != nil {
		return err
	}
	if s.Visibility == snippet_model.VisibilityPublic && !setting.Snippets.AllowPublic {
		return ErrInvalid{"snippets.error.public_not_allowed"}
	}
	// counted before the insert, so concurrent creations may pass the limit by a few
	if n, err := snippet_model.CountByOwner(ctx, owner.ID); err != nil {
		return err
	} else if n >= int64(setting.Snippets.MaxPerOwner) {
		return ErrInvalid{"snippets.error.too_many"}
	}
	s.OwnerID, s.Owner = owner.ID, owner
	if err := snippet_model.Insert(ctx, s); err != nil {
		return err
	}
	// git runs outside the transaction; a failure takes the row back
	path := s.RepoPath()
	err := initRepo(ctx, path)
	if err == nil {
		var commitID string
		if commitID, err = buildCommit(ctx, path, doer, "", files, "Create snippet"); err == nil {
			err = updateRef(ctx, path, commitID, "")
		}
		if err != nil {
			removeRepo(path)
		}
	}
	if err != nil {
		if err := db.WithTx(ctx, func(ctx context.Context) error { return snippet_model.Delete(ctx, s) }); err != nil {
			log.Error("Delete snippet %d after a failed creation: %v", s.ID, err)
		}
		removeEmptyOwnerDir(path)
		return err
	}
	// the owner was deleted meanwhile and took the row: its directory went before this one was made
	if _, err := snippet_model.GetSnippet(ctx, s.OwnerID, s.ID); errors.Is(err, snippet_model.ErrSnippetNotExist) {
		removeRepo(path)
		removeEmptyOwnerDir(path)
		return err
	}
	return nil
}

// removeEmptyOwnerDir removes the owner's directory of the snippet repository at path if nothing else is in it.
func removeEmptyOwnerDir(path string) {
	_ = os.Remove(filepath.Dir(path)) // fails, as it should, while the directory isn't empty
}

// LockRepo serializes the writes to the repository of snippet id (pushes, web edits, Compact and Delete): hold it
// until the write is done, and do the write with the context it returns. ErrBusy after lockWait.
func LockRepo(ctx context.Context, id int64) (context.Context, globallock.ReleaseFunc, error) {
	key := "snippet_" + strconv.FormatInt(id, 10)
	deadline := time.Now().Add(lockWait)
	for {
		// TryLock: a lock context with the wait's timeout would end the write too
		ok, held, release, err := globallock.TryLock(ctx, key)
		if err != nil || ok {
			return held, release, err
		}
		if time.Now().After(deadline) {
			return nil, nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Compact removes the objects that nothing reaches any more (a rewritten history, an edit that lost a race), so a
// snippet at its size limit can shrink again. Hold LockRepo: a write running meanwhile could lose its objects.
func Compact(ctx context.Context, path string) error {
	// the reflogs (core.logAllRefUpdates is on) would keep everything a rewrite left behind. A clone or fetch
	// running meanwhile (reads don't take the lock) can fail once when its pack is repacked away; accepted.
	_, _, err := git.NewCommand(ctx, "-c", "gc.reflogExpire=now", "-c", "gc.reflogExpireUnreachable=now", "gc", "--prune=now", "--quiet").
		RunStdString(&git.RunOpts{Dir: path})
	return err
}

// CompactIfOver runs Compact when the objects of the repository at path take more than limit bytes on disk and
// returns their size after it. Hold LockRepo.
func CompactIfOver(ctx context.Context, path string, limit int64) (int64, error) {
	size, err := objectsSize(path)
	if err != nil || size <= limit {
		return size, err
	}
	if err := Compact(ctx, path); err != nil {
		return 0, err
	}
	return objectsSize(path)
}

// Update writes title, description and visibility of s and commits files on lastCommit, the revision the doer
// edited (ErrChanged when the branch moved since); an unchanged tree makes no commit.
func Update(ctx context.Context, doer *user_model.User, s *snippet_model.Snippet, files []File, message, lastCommit string) error {
	if err := s.LoadOwner(ctx); err != nil {
		return err
	}
	if err := checkWrite(ctx, doer, s.Owner); err != nil {
		return err
	}
	stored, err := snippet_model.GetSnippet(ctx, s.OwnerID, s.ID)
	if err != nil {
		return err
	}
	if err := Validate(s.Title, files); err != nil {
		return err
	}
	// a public snippet may stay public (counting as internal) when public snippets were switched off after it was made
	if s.Visibility == snippet_model.VisibilityPublic && stored.Visibility != snippet_model.VisibilityPublic && !setting.Snippets.AllowPublic {
		return ErrInvalid{"snippets.error.public_not_allowed"}
	}
	if !commitIDPattern.MatchString(lastCommit) {
		return ErrChanged
	}
	ctx, release, err := LockRepo(ctx, s.ID)
	if err != nil {
		return err
	}
	defer release()
	path := s.RepoPath()
	if size, err := CompactIfOver(ctx, path, setting.Snippets.MaxSize); err != nil {
		return err
	} else if size > setting.Snippets.MaxSize {
		return ErrInvalid{"snippets.error.repo_full"}
	}
	if strings.TrimSpace(message) == "" {
		message = "Update snippet"
	}
	commitID, err := buildCommit(ctx, path, doer, lastCommit, files, message)
	if err != nil {
		return err
	}
	// git runs outside the transaction: the branch moves first (compare-and-swap) and is moved back when the row
	// can't be written
	if commitID != "" {
		if err := updateRef(ctx, path, commitID, lastCommit); err != nil {
			return err
		}
	}
	err = db.WithTx(ctx, func(ctx context.Context) error { return snippet_model.Update(ctx, s) })
	if err != nil && commitID != "" {
		if err := updateRef(ctx, path, lastCommit, commitID); err != nil {
			log.Error("Reset snippet %d to %s after a failed update: %v", s.ID, lastCommit, err)
		}
	}
	return err
}

// Delete deletes s and its git repository.
func Delete(ctx context.Context, doer *user_model.User, s *snippet_model.Snippet) error {
	if err := s.LoadOwner(ctx); err != nil {
		return err
	}
	if ok, err := snippet_model.CanWrite(ctx, s.Owner, doer); err != nil {
		return err
	} else if !ok {
		return util.ErrPermissionDenied
	}
	ctx, release, err := LockRepo(ctx, s.ID)
	if err != nil {
		return err
	}
	defer release()
	if err := db.WithTx(ctx, func(ctx context.Context) error { return snippet_model.Delete(ctx, s) }); err != nil {
		return err
	}
	removeRepo(s.RepoPath())
	return nil
}

// DeleteOwnerSnippets deletes the rows of every snippet of owner in ctx's transaction, which deletes owner; call
// RemoveOwnerSnippets after it committed.
func DeleteOwnerSnippets(ctx context.Context, owner *user_model.User) error {
	return snippet_model.DeleteByOwner(ctx, owner)
}

// RemoveOwnerSnippets removes the git repositories of the snippets of owner ownerID.
func RemoveOwnerSnippets(ownerID int64) error {
	return util.RemoveAll(snippet_model.OwnerPath(ownerID))
}

func removeRepo(path string) {
	if err := util.RemoveAll(path); err != nil {
		log.Error("Remove snippet repository %s: %v", path, err)
	}
}

// objectsSize is the size on disk of the objects of the repository at path.
func objectsSize(path string) (int64, error) {
	var size int64
	err := filepath.WalkDir(filepath.Join(path, "objects"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			size += info.Size()
		}
		return err
	})
	return size, err
}

func initRepo(ctx context.Context, path string) error {
	// never reuse what a failed removal left behind: it would show a deleted snippet's history in a new one
	if err := os.MkdirAll(filepath.Dir(path), os.ModePerm); err != nil {
		return err
	}
	if err := os.Mkdir(path, os.ModePerm); err != nil {
		return err
	}
	if err := git.InitRepository(ctx, path, true, git.Sha1ObjectFormat.Name()); err != nil {
		removeRepo(path)
		return err
	}
	if _, _, err := git.NewCommand(ctx, "symbolic-ref", "HEAD", branchRef).RunStdString(&git.RunOpts{Dir: path}); err != nil {
		removeRepo(path)
		return err
	}
	return nil
}

// buildCommit writes a commit on parent (a commit ID, "" for none) whose top-level regular files are files; the
// other entries of parent's tree (directories, symbolic links, submodules pushed with git) are kept as they are,
// and a file that was executable stays so. It returns "" when the tree didn't change. parent must be the branch's
// commit and editable (Revision.EditableFiles), else ErrChanged or an ErrInvalid.
func buildCommit(ctx context.Context, path string, doer *user_model.User, parent string, files []File, message string) (string, error) {
	gitRepo, err := git.OpenRepository(ctx, path)
	if err != nil {
		return "", err
	}
	defer gitRepo.Close()

	head, err := gitRepo.GetRefCommitID(branchRef)
	if err != nil {
		head = ""
	}
	if head != parent {
		return "", ErrChanged
	}
	var tree bytes.Buffer
	var parents []string
	var oldTree string
	executable := map[string]bool{}
	if parent != "" {
		rev := &Revision{Repo: gitRepo}
		if rev.Commit, err = gitRepo.GetCommit(parent); err != nil {
			return "", err
		}
		if _, err := rev.EditableFiles(); err != nil {
			return "", err
		}
		parents, oldTree = []string{parent}, rev.Commit.Tree.ID.String()
		entries, err := rev.Commit.ListEntries()
		if err != nil {
			return "", err
		}
		names := make(map[string]bool, len(files))
		for _, f := range files {
			names[strings.ToLower(f.Name)] = true
		}
		for _, e := range entries {
			switch {
			case e.IsExecutable():
				executable[e.Name()] = true
			case !e.IsRegular():
				if names[strings.ToLower(e.Name())] {
					return "", ErrInvalid{"snippets.error.file_duplicate"}
				}
				fmt.Fprintf(&tree, "%06o %s %s\t%s\x00", e.Mode(), e.Type(), e.ID, e.Name())
			}
		}
	}
	for _, f := range files {
		id, err := gitRepo.HashObject(strings.NewReader(f.Content))
		if err != nil {
			return "", err
		}
		mode := git.EntryModeBlob
		if executable[f.Name] {
			mode = git.EntryModeExec
		}
		fmt.Fprintf(&tree, "%06o blob %s\t%s\x00", mode, id, f.Name)
	}
	treeID, _, err := git.NewCommand(ctx, "mktree", "-z").RunStdString(&git.RunOpts{Dir: path, Stdin: &tree})
	if err != nil {
		return "", err
	}
	treeID = strings.TrimSpace(treeID)
	if treeID == oldTree {
		return "", nil
	}
	id, err := git.NewIDFromString(treeID)
	if err != nil {
		return "", err
	}
	sig := doer.NewGitSig()
	commitID, err := gitRepo.CommitTree(sig, sig, git.NewTree(gitRepo, id), git.CommitTreeOpts{Parents: parents, Message: message, NoGPGSign: true})
	if err != nil {
		return "", err
	}
	return commitID.String(), nil
}

// updateRef moves the branch from oldID ("" = no branch) to newID, or deletes it for an empty newID; ErrChanged
// when the branch isn't at oldID.
func updateRef(ctx context.Context, path, newID, oldID string) error {
	empty := git.Sha1ObjectFormat.EmptyObjectID().String()
	cmd := git.NewCommand(ctx, "update-ref")
	if newID == "" {
		cmd.AddArguments("-d").AddDynamicArguments(branchRef, oldID)
	} else {
		cmd.AddDynamicArguments(branchRef, newID, cmp.Or(oldID, empty))
	}
	if _, stderr, err := cmd.RunStdString(&git.RunOpts{Dir: path}); err != nil {
		if strings.Contains(stderr, "but expected") || strings.Contains(stderr, "cannot lock ref") {
			return ErrChanged
		}
		return err
	}
	return nil
}
