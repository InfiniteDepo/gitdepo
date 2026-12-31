// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// HistoryTimeout bounds every git command of the history API (blame, path history, ancestry).
var HistoryTimeout = time.Minute

// CommitsByFileFollow returns at most limit commits of the history of file from revision on, following renames
// (git log --follow), after skipping skip commits. file is a literal path, never a pathspec. git ignores --skip with --follow, so the skip is done here and
// git is stopped as soon as one commit more than the page has been read; hasMore tells whether there is one.
func (repo *Repository) CommitsByFileFollow(revision, file string, skip, limit int) (commits []*Commit, hasMore bool, err error) {
	ctx, cancel := context.WithCancel(repo.Ctx)
	defer cancel()

	stdoutReader, stdoutWriter := io.Pipe()
	done := make(chan error, 1)
	go func() {
		stderr := strings.Builder{}
		err := NewCommand(ctx, "log", "--follow", "--format=%H").AddDynamicArguments(revision).AddDashesAndList(file).
			Run(&RunOpts{Dir: repo.Path, Env: append(os.Environ(), "GIT_LITERAL_PATHSPECS=1"), Stdout: stdoutWriter, Stderr: &stderr, Timeout: HistoryTimeout})
		if err != nil {
			err = ConcatenateError(err, stderr.String())
		}
		_ = stdoutWriter.CloseWithError(err)
		done <- err
	}()

	ids := make([]string, 0, limit)
	scanner := bufio.NewScanner(stdoutReader)
	for n := 0; scanner.Scan(); n++ {
		if n < skip {
			continue
		}
		if len(ids) == limit {
			hasMore = true
			break
		}
		ids = append(ids, scanner.Text())
	}
	if hasMore {
		// stop git: the rest of the history is not needed
		cancel()
		_ = stdoutReader.Close()
		<-done
	} else {
		scanErr := scanner.Err()
		_ = stdoutReader.Close()
		if err := <-done; err != nil {
			return nil, false, err
		}
		if scanErr != nil {
			return nil, false, scanErr
		}
	}

	commits = make([]*Commit, 0, len(ids))
	for _, id := range ids {
		objectID, err := NewIDFromString(id)
		if err != nil {
			return nil, false, err
		}
		commit, err := repo.getCommit(objectID)
		if err != nil {
			return nil, false, err
		}
		commits = append(commits, commit)
	}
	return commits, hasMore, nil
}

// IsAncestor tells whether ancestor is an ancestor of descendant (a commit is its own ancestor).
func (repo *Repository) IsAncestor(ancestor, descendant string) (bool, error) {
	_, _, err := NewCommand(repo.Ctx, "merge-base", "--is-ancestor").AddDynamicArguments(ancestor, descendant).
		RunStdString(&RunOpts{Dir: repo.Path, Timeout: HistoryTimeout})
	if err == nil {
		return true, nil
	}
	if IsErrorExitCode(err, 1) && err.Stderr() == "" {
		return false, nil
	}
	return false, err
}

// MergeBaseOf returns the best common ancestor of two commits, "" when they share no history.
func (repo *Repository) MergeBaseOf(a, b string) (string, error) {
	stdout, _, err := NewCommand(repo.Ctx, "merge-base").AddDynamicArguments(a, b).
		RunStdString(&RunOpts{Dir: repo.Path, Timeout: HistoryTimeout})
	if err != nil {
		if IsErrorExitCode(err, 1) && err.Stderr() == "" {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(stdout), nil
}

// BlameLine is one line of a blame: the commit it comes from, its line number in the blamed file and its text.
type BlameLine struct {
	SHA     string
	Line    int
	Content string
}

// BlameCommitInfo is what git blame --porcelain tells about a commit.
type BlameCommitInfo struct {
	SHA           string
	Author        string
	AuthorMail    string
	AuthorTime    int64
	AuthorTZ      string
	Committer     string
	CommitterMail string
	CommitterTime int64
	CommitterTZ   string
	Summary       string
	Filename      string
	PreviousSHA   string
	PreviousPath  string
	Boundary      bool
}

// BlameLines blames the lines from..to (1-based, inclusive) of file at commitID, without .git-blame-ignore-revs.
// Commits are returned in the order they first appear.
func BlameLines(ctx context.Context, repoPath, commitID, file string, from, to int) ([]BlameLine, []*BlameCommitInfo, error) {
	stdout, _, err := NewCommandContextNoGlobals(ctx, "blame", "--porcelain").AddOptionFormat("-L%d,%d", from, to).
		AddDynamicArguments(commitID).AddDashesAndList(file).
		RunStdBytes(&RunOpts{Dir: repoPath, Timeout: HistoryTimeout})
	if err != nil {
		return nil, nil, err
	}
	return parseBlamePorcelain(stdout)
}

func parseBlamePorcelain(out []byte) ([]BlameLine, []*BlameCommitInfo, error) {
	var (
		lines   []BlameLine
		commits []*BlameCommitInfo
		byID    = map[string]*BlameCommitInfo{}
		cur     *BlameCommitInfo
		curLine int
	)
	for len(out) > 0 {
		var line []byte
		line, out, _ = bytes.Cut(out, []byte{'\n'})
		if len(line) > 0 && line[0] == '\t' {
			if cur == nil {
				return nil, nil, io.ErrUnexpectedEOF
			}
			lines = append(lines, BlameLine{SHA: cur.SHA, Line: curLine, Content: string(line[1:])})
			continue
		}
		key, value, _ := strings.Cut(string(line), " ")
		if len(key) >= 40 && isHex(key) {
			// "<sha> <orig line> <final line> [<lines in group>]"
			fields := strings.Fields(value)
			if len(fields) < 2 {
				return nil, nil, io.ErrUnexpectedEOF
			}
			n, err := strconv.Atoi(fields[1])
			if err != nil {
				return nil, nil, err
			}
			curLine = n
			if cur = byID[key]; cur == nil {
				cur = &BlameCommitInfo{SHA: key}
				byID[key] = cur
				commits = append(commits, cur)
			}
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "author":
			cur.Author = value
		case "author-mail":
			cur.AuthorMail = strings.TrimSuffix(strings.TrimPrefix(value, "<"), ">")
		case "author-time":
			cur.AuthorTime, _ = strconv.ParseInt(value, 10, 64)
		case "author-tz":
			cur.AuthorTZ = value
		case "committer":
			cur.Committer = value
		case "committer-mail":
			cur.CommitterMail = strings.TrimSuffix(strings.TrimPrefix(value, "<"), ">")
		case "committer-time":
			cur.CommitterTime, _ = strconv.ParseInt(value, 10, 64)
		case "committer-tz":
			cur.CommitterTZ = value
		case "summary":
			cur.Summary = value
		case "filename":
			cur.Filename = unquotePath(value)
		case "boundary":
			cur.Boundary = true
		case "previous":
			cur.PreviousSHA, cur.PreviousPath, _ = strings.Cut(value, " ")
			cur.PreviousPath = unquotePath(cur.PreviousPath)
		}
	}
	return lines, commits, nil
}

// unquotePath reads a path git C-quoted (one with special or non-ASCII characters, in double quotes).
func unquotePath(s string) string {
	if strings.HasPrefix(s, `"`) {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
