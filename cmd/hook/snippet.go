// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package hook

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"forgejo.org/modules/git"
)

const snippetBranchRef = "refs/heads/main"

var (
	errSnippetTooManyFiles = errors.New("too many files")
	errSnippetTooLarge     = errors.New("too large")
)

// snippetPreReceive checks a push to a snippet before git moves its ref (the pushed objects are still in the
// quarantine directory): only refs/heads/main, which can't be deleted; its revision has at most maxFiles entries and
// maxSize bytes of files; and the repository with the pushed objects takes at most maxSize bytes on disk.
func snippetPreReceive(ctx context.Context, limits string, in io.Reader) error {
	sizeText, filesText, _ := strings.Cut(limits, ":")
	maxSize, err1 := strconv.ParseInt(sizeText, 10, 64)
	maxFiles, err2 := strconv.ParseInt(filesText, 10, 64)
	if err1 != nil || err2 != nil || maxSize <= 0 || maxFiles <= 0 {
		return Fail(ctx, "Invalid snippet limits", "")
	}
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 3 {
			return Fail(ctx, "Invalid ref update", "")
		}
		if fields[2] != snippetBranchRef {
			return Fail(ctx, "A snippet has only the branch main: "+snippetBranchRef+" is the only ref you can push", "")
		}
		if git.IsEmptyCommitID(fields[1], nil) {
			return Fail(ctx, "The branch of a snippet can't be deleted", "")
		}
		switch err := checkSnippetTree(ctx, fields[1], maxSize, maxFiles); {
		case errors.Is(err, errSnippetTooManyFiles):
			return Fail(ctx, "A snippet may have at most "+strconv.FormatInt(maxFiles, 10)+" files and directories", "")
		case errors.Is(err, errSnippetTooLarge):
			return Fail(ctx, "The files of a snippet may have at most "+strconv.FormatInt(maxSize, 10)+" bytes together", "")
		case err != nil:
			return Fail(ctx, "Unable to check the pushed files", "")
		}
	}
	if err := scanner.Err(); err != nil {
		return Fail(ctx, "Unable to read the ref updates", "")
	}
	var size int64
	err := filepath.WalkDir(filepath.Join(os.Getenv("GIT_DIR"), "objects"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if size += info.Size(); size > maxSize {
			return errSnippetTooLarge
		}
		return nil
	})
	if errors.Is(err, errSnippetTooLarge) {
		return Fail(ctx, "A snippet's repository may take at most "+strconv.FormatInt(maxSize, 10)+" bytes", "")
	} else if err != nil {
		return Fail(ctx, "Unable to measure the repository", "")
	}
	return nil
}

// checkSnippetTree reads the tree of commit id entry by entry and stops git as soon as a limit is passed.
func checkSnippetTree(ctx context.Context, id string, maxSize, maxFiles int64) error {
	w := &snippetTreeWriter{maxSize: maxSize, maxFiles: maxFiles}
	err := git.NewCommand(ctx, "ls-tree", "-r", "-t", "-l", "-z").AddDynamicArguments(id + "^{commit}").
		Run(&git.RunOpts{Stdout: w})
	if w.err != nil {
		return w.err
	}
	return err
}

// snippetTreeWriter counts the entries of `ls-tree -r -t -l -z` and sums the sizes of the blobs.
type snippetTreeWriter struct {
	maxSize, maxFiles int64
	files, size       int64
	rest              []byte
	err               error
}

func (w *snippetTreeWriter) Write(p []byte) (int, error) {
	w.rest = append(w.rest, p...)
	for {
		i := bytes.IndexByte(w.rest, 0)
		if i < 0 {
			break
		}
		entry := w.rest[:i]
		w.rest = w.rest[i+1:]
		if w.files++; w.files > w.maxFiles {
			w.err = errSnippetTooManyFiles
			return 0, w.err
		}
		// <mode> <type> <id> <size>\t<path>; the size is "-" for trees and submodules
		meta, _, _ := bytes.Cut(entry, []byte{'\t'})
		fields := bytes.Fields(meta)
		if len(fields) != 4 || string(fields[3]) == "-" {
			continue
		}
		n, err := strconv.ParseInt(string(fields[3]), 10, 64)
		if err != nil {
			w.err = err
			return 0, err
		}
		if w.size += n; w.size > w.maxSize {
			w.err = errSnippetTooLarge
			return 0, w.err
		}
	}
	if len(w.rest) > 64<<10 { // no entry is that long
		w.err = errors.New("ls-tree entry too long")
		return 0, w.err
	}
	return len(p), nil
}
