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
	"forgejo.org/modules/setting"
)

const snippetBranchRef = "refs/heads/main"

var (
	errSnippetTooManyFiles   = errors.New("too many files")
	errSnippetTooLarge       = errors.New("too large")
	errSnippetTooManyCommits = errors.New("too many commits")
	errSnippetPushTooLarge   = errors.New("push too large")
)

// maxSnippetPushCommits is the most new commits one push to a snippet may bring.
const maxSnippetPushCommits = 1000

// inSnippetRepo reports whether the hook runs in a snippet's repository: below <repository root>/-snippets, where
// no repository of a user or an organization can be (no name starts with "-"). Git runs the hook in GIT_DIR.
func inSnippetRepo() bool {
	dir, err := os.Getwd()
	if err != nil {
		return false
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	root, err := filepath.EvalSymlinks(filepath.Join(setting.RepoRootPath, "-snippets"))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..")
}

// snippetLimits are [snippets] MAX_SIZE and MAX_FILES, lowered by the limits the server passed (EnvSnippetLimits).
func snippetLimits(limits string) (maxSize, maxFiles int64) {
	maxSize, maxFiles = setting.Snippets.MaxSize, int64(setting.Snippets.MaxFiles)
	sizeText, filesText, _ := strings.Cut(limits, ":")
	if n, err := strconv.ParseInt(sizeText, 10, 64); err == nil && n > 0 {
		maxSize = min(maxSize, n)
	}
	if n, err := strconv.ParseInt(filesText, 10, 64); err == nil && n > 0 {
		maxFiles = min(maxFiles, n)
	}
	return maxSize, maxFiles
}

// snippetPreReceive checks a push to a snippet before git moves its ref (the pushed objects are still in the
// quarantine directory): only refs/heads/main, which can't be deleted; at most maxSnippetPushCommits new commits,
// each with at most maxFiles entries and maxSize bytes of files; the new objects at most maxSize bytes uncompressed;
// what the new branch reaches at most maxSize bytes on disk; and the whole repository with the pushed objects at
// most twice that, which leaves room for a rewritten history until the server prunes what it left behind.
func snippetPreReceive(ctx context.Context, limits string, in io.Reader) error {
	maxSize, maxFiles := snippetLimits(limits)
	if maxSize <= 0 || maxFiles <= 0 {
		return Fail(ctx, "Invalid snippet limits", "")
	}
	newID := ""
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
		newID = fields[1]
		switch err := checkSnippetPush(ctx, newID, maxSize, maxFiles); {
		case errors.Is(err, errSnippetTooManyCommits):
			return Fail(ctx, "A push to a snippet may bring at most "+strconv.Itoa(maxSnippetPushCommits)+" new commits", "")
		case errors.Is(err, errSnippetTooManyFiles):
			return Fail(ctx, "A snippet may have at most "+strconv.FormatInt(maxFiles, 10)+" files and directories", "")
		case errors.Is(err, errSnippetTooLarge):
			return Fail(ctx, "The files of a snippet may have at most "+strconv.FormatInt(maxSize, 10)+" bytes together", "")
		case errors.Is(err, errSnippetPushTooLarge):
			return Fail(ctx, "A push to a snippet may bring at most "+strconv.FormatInt(maxSize, 10)+" bytes", "")
		case err != nil:
			return Fail(ctx, "Unable to check the pushed files", "")
		}
	}
	if err := scanner.Err(); err != nil {
		return Fail(ctx, "Unable to read the ref updates", "")
	}
	tooLarge := "A snippet's repository may take at most " + strconv.FormatInt(maxSize, 10) + " bytes"
	if newID != "" {
		out, _, err := git.NewCommand(ctx, "rev-list", "--objects", "--disk-usage").AddDynamicArguments(newID).RunStdString(nil)
		if err != nil {
			return Fail(ctx, "Unable to measure the repository", "")
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64); err != nil {
			return Fail(ctx, "Unable to measure the repository", "")
		} else if n > maxSize {
			return Fail(ctx, tooLarge, "")
		}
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
		if size += info.Size(); size > 2*maxSize {
			return errSnippetTooLarge
		}
		return nil
	})
	if errors.Is(err, errSnippetTooLarge) {
		return Fail(ctx, tooLarge, "")
	} else if err != nil {
		return Fail(ctx, "Unable to measure the repository", "")
	}
	return nil
}

// checkSnippetPush checks every commit the push brings (not only its tip, whose history the snippet's pages show
// as well) and the uncompressed size of all the objects it brings, so no single blob is above maxSize either.
func checkSnippetPush(ctx context.Context, newID string, maxSize, maxFiles int64) error {
	out, _, err := git.NewCommand(ctx, "rev-list").AddOptionFormat("--max-count=%d", maxSnippetPushCommits+1).
		AddDynamicArguments(newID).AddArguments("--not", "--all").RunStdString(nil)
	if err != nil {
		return err
	}
	commits := strings.Fields(out)
	if len(commits) > maxSnippetPushCommits {
		return errSnippetTooManyCommits
	}
	for _, id := range commits {
		if err := checkSnippetTree(ctx, id, maxSize, maxFiles); err != nil {
			return err
		}
	}
	// the commits passed their limits, so the list of their objects is bounded
	objects, _, err := git.NewCommand(ctx, "rev-list", "--objects", "--no-object-names").AddDynamicArguments(newID).
		AddArguments("--not", "--all").RunStdBytes(nil)
	if err != nil {
		return err
	}
	w := &snippetSizeWriter{maxSize: maxSize}
	runErr := git.NewCommand(ctx, "cat-file", "--batch-check=%(objectsize)").
		Run(&git.RunOpts{Stdin: bytes.NewReader(objects), Stdout: w})
	if w.err != nil {
		return w.err
	}
	return runErr
}

// snippetSizeWriter sums the sizes `cat-file --batch-check=%(objectsize)` prints.
type snippetSizeWriter struct {
	maxSize, size int64
	rest          []byte
	err           error
}

func (w *snippetSizeWriter) Write(p []byte) (int, error) {
	w.rest = append(w.rest, p...)
	for {
		i := bytes.IndexByte(w.rest, '\n')
		if i < 0 {
			break
		}
		n, err := strconv.ParseInt(string(w.rest[:i]), 10, 64)
		w.rest = w.rest[i+1:]
		if err != nil {
			w.err = err
			return 0, err
		}
		if w.size += n; w.size > w.maxSize {
			w.err = errSnippetPushTooLarge
			return 0, w.err
		}
	}
	if len(w.rest) > 64 {
		w.err = errors.New("cat-file line too long")
		return 0, w.err
	}
	return len(p), nil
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
