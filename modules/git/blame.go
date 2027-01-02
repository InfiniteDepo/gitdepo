// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bufio"
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"os"

	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
)

// BlamePart represents block of blame - continuous lines with one sha
type BlamePart struct {
	Sha          string
	Lines        []string
	PreviousSha  string
	PreviousPath string
}

// BlameReader returns part of file blame one by one
type BlameReader struct {
	bufferedReader *bufio.Reader
	lastSha        *string
	objectFormat   ObjectFormat
}

// NextPart returns next part of blame (sequential code lines with the same commit)
func (r *BlameReader) NextPart() (*BlamePart, error) {
	var blamePart *BlamePart

	if r.lastSha != nil {
		blamePart = &BlamePart{
			Sha:   *r.lastSha,
			Lines: make([]string, 0),
		}
	}

	const previousHeader = "previous "
	var lineBytes []byte
	var isPrefix bool
	var err error

	for err != io.EOF {
		lineBytes, isPrefix, err = r.bufferedReader.ReadLine()
		if err != nil && err != io.EOF {
			return blamePart, err
		}

		if len(lineBytes) == 0 {
			// isPrefix will be false
			continue
		}

		var objectID string
		objectFormatLength := r.objectFormat.FullLength()

		if len(lineBytes) > objectFormatLength && lineBytes[objectFormatLength] == ' ' && r.objectFormat.IsValid(string(lineBytes[0:objectFormatLength])) {
			objectID = string(lineBytes[0:objectFormatLength])
		}
		if len(objectID) > 0 {
			if blamePart == nil {
				blamePart = &BlamePart{
					Sha:   objectID,
					Lines: make([]string, 0),
				}
			}

			if blamePart.Sha != objectID {
				r.lastSha = &objectID
				// need to munch to end of line...
				for isPrefix {
					_, isPrefix, err = r.bufferedReader.ReadLine()
					if err != nil && err != io.EOF {
						return blamePart, err
					}
				}
				return blamePart, nil
			}
		} else if lineBytes[0] == '\t' {
			blamePart.Lines = append(blamePart.Lines, string(lineBytes[1:]))
		} else if bytes.HasPrefix(lineBytes, []byte(previousHeader)) {
			offset := len(previousHeader) // already includes a space
			blamePart.PreviousSha = string(lineBytes[offset : offset+objectFormatLength])
			offset += objectFormatLength + 1 // +1 for space
			blamePart.PreviousPath = string(lineBytes[offset:])
		}

		// need to munch to end of line...
		for isPrefix {
			_, isPrefix, err = r.bufferedReader.ReadLine()
			if err != nil && err != io.EOF {
				return blamePart, err
			}
		}
	}

	r.lastSha = nil

	return blamePart, nil
}

func tryCreateBlameIgnoreRevsFile(commit *Commit) *string {
	entry, err := commit.GetTreeEntryByPath(".git-blame-ignore-revs")
	if err != nil {
		return nil
	}

	r, err := entry.Blob().DataAsync()
	if err != nil {
		return nil
	}
	defer r.Close()

	f, err := os.CreateTemp("", "gitea_git-blame-ignore-revs")
	if err != nil {
		return nil
	}

	_, err = io.Copy(f, r)
	_ = f.Close()
	if err != nil {
		_ = util.Remove(f.Name())
		return nil
	}

	return new(f.Name())
}

// BlameOptions say what Repository.GetBlame blames.
type BlameOptions struct {
	NoIgnoreRevs bool  // without .git-blame-ignore-revs
	MaxSize      int64 // a file of this size or more isn't blamed
	From, To     int   // only these lines of a file (1-based, inclusive; To is cut at its end), 0 for the whole file
}

// Blame is what the blame of a path in a commit shows, apart from the users of its commits and the highlighting.
type Blame struct {
	ObjectFormat         string // of the repository
	Mode                 EntryMode
	Size                 int64
	TotalLines           int               // of a range of a file: how many lines the file has
	UsesIgnoreRevs       bool              // .git-blame-ignore-revs was applied
	FaultyIgnoreRevsFile bool              // git failed with .git-blame-ignore-revs, so it was blamed without it
	Language             string            // of the whole file: the attribute linguist-language or gitlab-language, without its options
	Porcelain            []byte            // the output of git blame --porcelain, nil when nothing was blamed
	Raw                  map[string][]byte // of the whole file: the commits it names, as git stores them. Set by GetBlame for ReadBlame.

	commits map[string]*Commit
}

// GetBlame blames treePath in a commit. A folder, a file of opts.MaxSize or more, and for a range anything but a
// file or lines past its end are not blamed: the Blame then only says what the path is. A .git-blame-ignore-revs
// that makes git fail is left out.
func (repo *Repository) GetBlame(ctx context.Context, commitID, treePath string, opts BlameOptions) (*Blame, error) {
	commit, err := repo.GetCommit(commitID)
	if err != nil {
		return nil, err
	}
	entry, err := commit.GetTreeEntryByPath(treePath)
	if err != nil {
		return nil, err
	}
	b := &Blame{ObjectFormat: commit.ID.Type().Name(), Mode: entry.Mode()}
	if entry.IsDir() {
		return b, nil
	}
	b.Size = entry.Blob().Size()
	if b.Size >= opts.MaxSize {
		return b, nil
	}
	to := opts.To
	if opts.From > 0 {
		if !entry.IsRegular() && !entry.IsExecutable() {
			return b, nil
		}
		if b.TotalLines, err = countLines(entry.Blob()); err != nil {
			return nil, err
		}
		if to = min(to, b.TotalLines); opts.From > to {
			return b, nil
		}
	}
	b.Porcelain, b.UsesIgnoreRevs, err = runBlame(ctx, repo.Path, commit, treePath, opts.NoIgnoreRevs, opts.From, to)
	if err != nil && b.UsesIgnoreRevs {
		b.UsesIgnoreRevs, b.FaultyIgnoreRevsFile = false, true
		b.Porcelain, _, err = runBlame(ctx, repo.Path, commit, treePath, true, opts.From, to)
	}
	if err != nil || opts.From > 0 {
		return b, err
	}

	language, err := repo.GitAttributeFirst(commit.ID.String(), treePath, "linguist-language", "gitlab-language")
	if err != nil {
		log.Error("Unable to get file language for %s:%s. Error: %v", repo.Path, treePath, err)
	}
	b.Language = language.Prefix()
	_, commits, err := parseBlamePorcelain(b.Porcelain)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(commits))
	for _, c := range commits {
		ids = append(ids, c.SHA)
	}
	if b.Raw, err = repo.rawCommits(ctx, ids); err != nil {
		return nil, err
	}
	return b, nil
}

// runBlame runs git blame --porcelain, of the lines from..to unless from is 0, with .git-blame-ignore-revs if the
// commit has one and not bypass.
func runBlame(ctx context.Context, repoPath string, commit *Commit, file string, bypass bool, from, to int) (_ []byte, usesIgnoreRevs bool, _ error) {
	cmd := NewCommandContextNoGlobals(ctx, "blame", "--porcelain")
	opts := &RunOpts{Dir: repoPath, UseContextTimeout: true}
	if !bypass {
		if ignoreRevsFile := tryCreateBlameIgnoreRevsFile(commit); ignoreRevsFile != nil {
			defer util.Remove(*ignoreRevsFile) //nolint:errcheck
			cmd.AddOptionValues("--ignore-revs-file", *ignoreRevsFile)
			usesIgnoreRevs = true
		}
	}
	if from > 0 { // the API's range, which is bounded like the other history queries
		cmd.AddOptionFormat("-L%d,%d", from, to)
		opts = &RunOpts{Dir: repoPath, Timeout: HistoryTimeout}
	}
	stdout, _, err := cmd.AddDynamicArguments(commit.ID.String()).AddDashesAndList(file).RunStdBytes(opts)
	return stdout, usesIgnoreRevs, err
}

// countLines counts the lines of a blob as git blame does: a last line without a newline is one.
func countLines(blob *Blob) (int, error) {
	r, err := blob.DataAsync()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	buf := make([]byte, 32*1024)
	lines, last := 0, byte('\n')
	for {
		n, err := r.Read(buf)
		lines += bytes.Count(buf[:n], []byte{'\n'})
		if n > 0 {
			last = buf[n-1]
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if last != '\n' {
		lines++
	}
	return lines, nil
}

// WriteBlame writes the Blame of GetBlame to w: the length of its encoded form on a line, then that (see ReadBlame).
// Names and messages are kept as git has them, also those that aren't UTF-8.
func (repo *Repository) WriteBlame(ctx context.Context, commitID, treePath string, opts BlameOptions, w io.Writer) error {
	b, err := repo.GetBlame(ctx, commitID, treePath, opts)
	if err != nil {
		return err
	}
	return writeSized(w, b)
}

// ReadBlame reads the output of WriteBlame to its end, so an output that was cut off is an error. The commits belong
// to repo, which may be nil.
func ReadBlame(repo *Repository, r io.Reader) (*Blame, error) {
	br := bufio.NewReader(r)
	encoded, err := readSized(br)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, br); err != nil { // the error of a pod that failed after its answer
		return nil, err
	}
	b := &Blame{}
	if err := gob.NewDecoder(bytes.NewReader(encoded)).Decode(b); err != nil {
		return nil, err
	}
	if ObjectFormatFromName(b.ObjectFormat) == nil {
		return nil, fmt.Errorf("a blame of the object format %q", b.ObjectFormat)
	}
	if b.commits, err = decodeCommits(repo, b.Raw); err != nil {
		return nil, err
	}
	b.Raw = nil
	return b, nil
}

// Commit returns a commit the blame of the whole file names, nil for another.
func (b *Blame) Commit(id string) *Commit { return b.commits[id] }

// Parts returns the blame as the page shows it: the parts of consecutive lines of one commit, each with the commit
// before it.
func (b *Blame) Parts() ([]*BlamePart, error) {
	br := &BlameReader{bufferedReader: bufio.NewReader(bytes.NewReader(b.Porcelain)), objectFormat: ObjectFormatFromName(b.ObjectFormat)}
	previousHelper := make(map[string]*BlamePart)
	parts := make([]*BlamePart, 0, 5)
	for {
		part, err := br.NextPart()
		if err != nil {
			return nil, fmt.Errorf("BlameReader.NextPart failed: %w", err)
		}
		if part == nil {
			return parts, nil
		}
		if prev, ok := previousHelper[part.Sha]; ok {
			if part.PreviousSha == "" {
				part.PreviousSha = prev.PreviousSha
				part.PreviousPath = prev.PreviousPath
			}
		} else {
			previousHelper[part.Sha] = part
		}
		parts = append(parts, part)
	}
}

// Lines returns the blamed lines as the API shows them, with the commits in the order they first appear.
func (b *Blame) Lines() ([]BlameLine, []*BlameCommitInfo, error) {
	return parseBlamePorcelain(b.Porcelain)
}
