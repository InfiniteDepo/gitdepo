// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package snippet creates, edits, reads and deletes snippets and their git repositories.
package snippet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"forgejo.org/models/db"
	snippet_model "forgejo.org/models/snippet"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

const (
	// Branch is the branch the web shows and edits.
	Branch    = "main"
	branchRef = "refs/heads/" + Branch
	// MaxFiles is the most files a snippet edited on the web may have.
	MaxFiles = 50
	// MaxTitle is the longest title, in characters.
	MaxTitle = 255
	// maxDiff is the most bytes of a revision's diff that are shown.
	maxDiff = 1 << 20
)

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
	if len(files) == 0 || len(files) > MaxFiles {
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

// Create creates a snippet of owner with its first commit, by doer, who must be allowed to write there.
func Create(ctx context.Context, doer, owner *user_model.User, s *snippet_model.Snippet, files []File) error {
	if ok, err := snippet_model.CanWrite(ctx, owner, doer); err != nil {
		return err
	} else if !ok {
		return util.ErrPermissionDenied
	}
	if err := Validate(s.Title, files); err != nil {
		return err
	}
	if s.Visibility == snippet_model.VisibilityPublic && !setting.Snippets.AllowPublic {
		return ErrInvalid{"snippets.error.public_not_allowed"}
	}
	s.OwnerID, s.Owner = owner.ID, owner
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := snippet_model.Insert(ctx, s); err != nil {
			return err
		}
		path := s.RepoPath()
		if err := initRepo(ctx, path); err != nil {
			return err
		}
		if err := commitFiles(ctx, path, doer, files, "Create snippet"); err != nil {
			removeRepo(path)
			return err
		}
		return nil
	})
}

// Update writes title, description and visibility of s and commits files when they changed.
func Update(ctx context.Context, doer *user_model.User, s *snippet_model.Snippet, files []File, message string) error {
	if err := s.LoadOwner(ctx); err != nil {
		return err
	}
	if ok, err := snippet_model.CanWrite(ctx, s.Owner, doer); err != nil {
		return err
	} else if !ok {
		return util.ErrPermissionDenied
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
	if strings.TrimSpace(message) == "" {
		message = "Update snippet"
	}
	if err := commitFiles(ctx, s.RepoPath(), doer, files, message); err != nil {
		return err
	}
	return snippet_model.Update(ctx, s)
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

// commitFiles commits files as the whole set of files of the snippet; directories (pushed with git) are kept. An
// unchanged tree makes no commit.
func commitFiles(ctx context.Context, path string, doer *user_model.User, files []File, message string) error {
	gitRepo, err := git.OpenRepository(ctx, path)
	if err != nil {
		return err
	}
	defer gitRepo.Close()

	oldID := git.Sha1ObjectFormat.EmptyObjectID().String()
	var parents []string
	var oldTree string
	if head, err := gitRepo.GetRefCommitID(branchRef); err == nil {
		commit, err := gitRepo.GetCommit(head)
		if err != nil {
			return err
		}
		oldID, parents, oldTree = head, []string{head}, commit.Tree.ID.String()
	}

	var tree bytes.Buffer
	if len(parents) > 0 {
		commit, err := gitRepo.GetCommit(oldID)
		if err != nil {
			return err
		}
		entries, err := commit.ListEntries()
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() || e.IsSubmodule() {
				fmt.Fprintf(&tree, "%06o %s %s\t%s\x00", e.Mode(), e.Type(), e.ID, e.Name())
			}
		}
	}
	for _, f := range files {
		id, err := gitRepo.HashObject(strings.NewReader(f.Content))
		if err != nil {
			return err
		}
		fmt.Fprintf(&tree, "%06o blob %s\t%s\x00", git.EntryModeBlob, id, f.Name)
	}
	treeID, _, err := git.NewCommand(ctx, "mktree", "-z").RunStdString(&git.RunOpts{Dir: path, Stdin: &tree})
	if err != nil {
		return err
	}
	treeID = strings.TrimSpace(treeID)
	if treeID == oldTree {
		return nil
	}
	id, err := git.NewIDFromString(treeID)
	if err != nil {
		return err
	}
	sig := doer.NewGitSig()
	commitID, err := gitRepo.CommitTree(sig, sig, git.NewTree(gitRepo, id), git.CommitTreeOpts{Parents: parents, Message: message, NoGPGSign: true})
	if err != nil {
		return err
	}
	if _, stderr, err := git.NewCommand(ctx, "update-ref").AddDynamicArguments(branchRef, commitID.String(), oldID).RunStdString(&git.RunOpts{Dir: path}); err != nil {
		if strings.Contains(stderr, "but expected") || strings.Contains(stderr, "cannot lock ref") {
			return ErrChanged
		}
		return err
	}
	return nil
}
