// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package files

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	"forgejo.org/modules/git"
	"forgejo.org/modules/lfs"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// ErrTooManyFiles is returned when a change names more files than [repository.editor] MAX_CHANGE_FILES.
type ErrTooManyFiles struct {
	Count, Max int
}

func (err ErrTooManyFiles) Error() string {
	return fmt.Sprintf("a change can contain at most %d files, got %d", err.Max, err.Count)
}

// ErrInvalidBaseCommit is returned for a base commit that is not a full commit ID of the repository's object format.
type ErrInvalidBaseCommit struct {
	Given string
}

func (err ErrInvalidBaseCommit) Error() string {
	return "base_sha must be a full commit SHA: " + err.Given
}

// ErrFileAboveLFSThreshold is returned for a file larger than [repository.editor] LFS_THRESHOLD
// whose path no .gitattributes rule tracks with LFS.
type ErrFileAboveLFSThreshold struct {
	Path      string
	Size      int64
	Threshold int64
}

func (err ErrFileAboveLFSThreshold) Error() string {
	return fmt.Sprintf("%s is %d bytes, above the LFS threshold of %d bytes: track it with LFS in .gitattributes (the same change may add the rule)", err.Path, err.Size, err.Threshold)
}

// checkChangeSet refuses a change that is too large or names one path twice: every
// operation of a change applies to the same base tree, so each path may appear once.
func checkChangeSet(files []*ChangeRepoFile) error {
	if limit := setting.Repository.Editor.MaxChangeFiles; limit > 0 && len(files) > limit {
		return ErrTooManyFiles{Count: len(files), Max: limit}
	}
	seen := make(map[string]bool, len(files))
	targets := make(map[string]bool, len(files))
	for _, file := range files {
		paths := []string{file.Options.treePath}
		if file.Operation == "update" && file.Options.fromTreePath != file.Options.treePath {
			paths = append(paths, file.Options.fromTreePath)
		}
		for _, p := range paths {
			if seen[p] {
				return models.ErrFilePathInvalid{Message: "a change names this path more than once: " + p, Path: p}
			}
			seen[p] = true
		}
		if file.Operation != "delete" {
			targets[file.Options.treePath] = true
		}
	}
	// a written path must not be a directory of another written path: the index would
	// silently replace one with the other
	for p := range targets {
		for dir := path.Dir(p); dir != "."; dir = path.Dir(dir) {
			if targets[dir] {
				return models.ErrFilePathInvalid{Message: "a change writes a file where it also creates a directory: " + dir, Path: dir}
			}
		}
	}
	return nil
}

// checkDeletedFilesExist checks with one ls-files that every deleted path is a file in the index.
func checkDeletedFilesExist(t *TemporaryUploadRepository, files []*ChangeRepoFile) error {
	var deleted []string
	for _, file := range files {
		if file.Operation == "delete" {
			deleted = append(deleted, file.Options.treePath)
		}
	}
	if len(deleted) == 0 {
		return nil
	}
	inIndex, err := t.LsFiles(deleted...)
	if err != nil {
		return fmt.Errorf("DeleteRepoFile: %w", err)
	}
	for _, p := range deleted {
		if !slices.Contains(inIndex, p) {
			return models.ErrRepoFileDoesNotExist{Path: p}
		}
	}
	return nil
}

// isGitAttributes is true for the paths whose content changes the attributes of others.
func isGitAttributes(p string) bool {
	return path.Base(p) == ".gitattributes"
}

// applyChanges writes the change into the temporary repository's index with a fixed number
// of git calls, so the cost follows the size of the change: removals and .gitattributes
// first, then one attribute check, one hash-object and one update-index for the rest.
func applyChanges(ctx context.Context, t *TemporaryUploadRepository, files []*ChangeRepoFile, repoID int64, hasOldBranch bool) error {
	for _, file := range files {
		switch file.Operation {
		case "create", "update", "delete":
		default:
			return fmt.Errorf("invalid file operation: %s %s, supported operations are create, update, delete", file.Operation, file.Options.treePath)
		}
	}

	var removed []string
	var first, rest []*ChangeRepoFile
	for _, file := range files {
		switch {
		case file.Operation == "delete":
			removed = append(removed, file.Options.treePath)
		case isGitAttributes(file.Options.treePath):
			first = append(first, file)
		default:
			rest = append(rest, file)
		}
		if file.Operation == "update" && hasOldBranch && file.Options.fromTreePath != file.Options.treePath {
			removed = append(removed, file.Options.fromTreePath)
		}
	}
	if err := t.writeIndex(removed, first, nil); err != nil {
		return err
	}

	// the attributes come from the index, so the .gitattributes of this change already apply
	pointers := make([]*lfs.Pointer, len(rest))
	if setting.LFS.StartServer && hasOldBranch && len(rest) > 0 {
		checker, err := t.gitRepo.GitAttributeChecker("", "filter")
		if err != nil {
			return err
		}
		defer checker.Close()
		threshold := setting.Repository.Editor.LFSThreshold
		for i, file := range rest {
			attrs, err := checker.CheckPath(file.Options.treePath)
			if err != nil {
				return err
			}
			if attrs["filter"] != "lfs" {
				if threshold > 0 {
					size, err := file.ContentReader.Seek(0, io.SeekEnd)
					if err != nil {
						return err
					}
					if size > threshold {
						return ErrFileAboveLFSThreshold{Path: file.Options.treePath, Size: size, Threshold: threshold}
					}
				}
				continue
			}
			if _, err := file.ContentReader.Seek(0, io.SeekStart); err != nil {
				return err
			}
			pointer, err := lfs.GeneratePointer(file.ContentReader)
			if err != nil {
				return err
			}
			pointers[i] = &pointer
		}
	}

	if err := t.writeIndex(nil, rest, pointers); err != nil {
		return err
	}

	contentStore := lfs.NewContentStore()
	for i, pointer := range pointers {
		if pointer == nil {
			continue
		}
		if err := storeLFSObject(ctx, contentStore, *pointer, rest[i].ContentReader, repoID); err != nil {
			return err
		}
	}
	return nil
}

// writeIndex removes the paths and writes the files (as their LFS pointer where one is given)
// into the index: one hash-object for every blob and one update-index for every entry.
func (t *TemporaryUploadRepository) writeIndex(removed []string, files []*ChangeRepoFile, pointers []*lfs.Pointer) error {
	if len(removed) == 0 && len(files) == 0 {
		return nil
	}
	hashes, err := t.hashFiles(files, pointers)
	if err != nil {
		return err
	}

	objectFormat, err := t.gitRepo.GetObjectFormat()
	if err != nil {
		return err
	}
	stdin := new(bytes.Buffer)
	for _, p := range removed {
		fmt.Fprintf(stdin, "0 %s\t%s\x00", objectFormat.EmptyObjectID(), p)
	}
	for i, file := range files {
		fmt.Fprintf(stdin, "%s %s\t%s\x00", file.Options.entryMode, hashes[i], file.Options.treePath)
	}
	stderr := new(bytes.Buffer)
	if err := git.NewCommand(t.ctx, "update-index", "-z", "--index-info").
		Run(&git.RunOpts{Dir: t.basePath, Stdin: stdin, Stderr: stderr}); err != nil {
		log.Error("Unable to update-index for temporary repo: %s (%s) Error: %v\nstderr: %s", t.repo.FullName(), t.basePath, err, stderr)
		return fmt.Errorf("Unable to update-index for temporary repo: %s Error: %w", t.repo.FullName(), err)
	}
	// update-index skips a path it refuses (e.g. one NTFS or HFS would read as .git) with
	// only a warning: refuse the change rather than commit it without the file
	if msg := stderr.String(); strings.Contains(msg, "Ignoring path") {
		return models.ErrFilePathInvalid{Message: strings.TrimSpace(msg)}
	}
	return nil
}

// hashFiles writes every blob into the object database with one hash-object call.
func (t *TemporaryUploadRepository) hashFiles(files []*ChangeRepoFile, pointers []*lfs.Pointer) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	dir, err := os.MkdirTemp(t.basePath, "change-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	paths := new(bytes.Buffer)
	for i, file := range files {
		name := filepath.Join(dir, strconv.Itoa(i))
		var content io.Reader = file.ContentReader
		if pointers != nil && pointers[i] != nil {
			content = strings.NewReader(pointers[i].StringContent())
		} else if _, err := file.ContentReader.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		if err := writeFile(name, content); err != nil {
			return nil, err
		}
		paths.WriteString(name + "\n")
	}

	stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
	if err := git.NewCommand(t.ctx, "hash-object", "-w", "--no-filters", "--stdin-paths").
		Run(&git.RunOpts{Dir: t.basePath, Stdin: paths, Stdout: stdout, Stderr: stderr}); err != nil {
		log.Error("Unable to hash-object to temporary repo: %s (%s) Error: %v\nstderr: %s", t.repo.FullName(), t.basePath, err, stderr)
		return nil, fmt.Errorf("Unable to hash-object to temporary repo: %s Error: %w", t.repo.FullName(), err)
	}
	hashes := strings.Fields(stdout.String())
	if len(hashes) != len(files) {
		return nil, fmt.Errorf("hash-object returned %d hashes for %d files", len(hashes), len(files))
	}
	return hashes, nil
}

func writeFile(name string, content io.Reader) error {
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, content); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// storeLFSObject records the LFS object for the repository and stores its content if it is new.
func storeLFSObject(ctx context.Context, contentStore *lfs.ContentStore, pointer lfs.Pointer, content io.ReadSeeker, repoID int64) error {
	meta, err := git_model.NewLFSMetaObject(ctx, repoID, pointer)
	if err != nil {
		return err
	}
	exist, err := contentStore.Exists(meta.Pointer)
	if err != nil || exist {
		return err
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := contentStore.Put(meta.Pointer, content); err != nil {
		if _, err2 := git_model.RemoveLFSMetaObjectByOid(ctx, repoID, meta.Oid); err2 != nil {
			return fmt.Errorf("unable to remove failed inserted LFS object %s: %v (Prev Error: %w)", meta.Oid, err2, err)
		}
		return err
	}
	return nil
}
