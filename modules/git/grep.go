// Copyright 2024 The Gitea Authors. All rights reserved.
// Copyright 2024 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

type GrepResult struct {
	Filename          string
	LineNumbers       []int
	LineCodes         []string
	HighlightedRanges [][3]int
}

type GrepMode int

const (
	FixedGrepMode GrepMode = iota
	FixedAnyGrepMode
	RegExpGrepMode
)

// llu:TrKeysSuffix search.
var GrepSearchOptions = [3]string{"exact", "union", "regexp"}

func (mode GrepMode) String() string {
	return GrepSearchOptions[mode]
}

type GrepOptions struct {
	RefName           string
	MaxResultLimit    int
	MatchesPerFile    int // >= git 2.38
	ContextLineNumber int
	Mode              GrepMode
	Filename          string
	MaxOutputBytes    int // stop reading git's output after this many bytes
}

// grepMaxLineBytes is the most of one matched line that is kept; the rest of a longer line is skipped.
const grepMaxLineBytes = 1024

func (opts *GrepOptions) ensureDefaults() {
	opts.RefName = cmp.Or(opts.RefName, "HEAD")
	opts.MaxResultLimit = cmp.Or(opts.MaxResultLimit, 50)
	opts.MatchesPerFile = cmp.Or(opts.MatchesPerFile, 20)
	opts.MaxOutputBytes = cmp.Or(opts.MaxOutputBytes, 4<<20)
}

// readGrepLine reads one line without its newline, keeping at most grepMaxLineBytes of it (cut at a
// rune start) and counting every byte read in *n, so a very long line never sits in memory whole.
func readGrepLine(r *bufio.Reader, n *int) (string, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		*n += len(chunk)
		if len(line) < grepMaxLineBytes+utf8.UTFMax {
			line = append(line, chunk[:min(len(chunk), grepMaxLineBytes+utf8.UTFMax-len(line))]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && (err != io.EOF || len(line) == 0) {
			return "", err
		}
		line = bytes.TrimSuffix(line, []byte{'\n'})
		if len(line) > grepMaxLineBytes {
			cut := grepMaxLineBytes
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			line = line[:cut]
		}
		return string(line), nil
	}
}

func hasPrefixFold(s, t string) bool {
	if len(s) < len(t) {
		return false
	}
	return strings.EqualFold(s[:len(t)], t)
}

func GrepSearch(ctx context.Context, repo *Repository, search string, opts GrepOptions) ([]*GrepResult, error) {
	results, _, err := GrepSearchLimited(ctx, repo, search, opts)
	return results, err
}

// GrepSearchLimited is GrepSearch, and tells whether a limit cut the search short: MaxResultLimit files found
// with more to come, MaxOutputBytes read, or the git grep timeout.
func GrepSearchLimited(ctx context.Context, repo *Repository, search string, opts GrepOptions) (_ []*GrepResult, incomplete bool, _ error) {
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, false, fmt.Errorf("unable to create os pipe to grep: %w", err)
	}
	defer func() {
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
	}()

	opts.ensureDefaults()

	/*
	 The output is like this ("^@" means \x00; the first number denotes the line,
	 the second number denotes the column of the first match in line):

	 HEAD:.air.toml
	 6^@8^@bin = "gitea"

	 HEAD:.changelog.yml
	 2^@10^@repo: go-gitea/gitea
	*/
	var results []*GrepResult
	// -I skips binary files
	cmd := NewCommand(ctx, "grep",
		"-I", "--null", "--break", "--heading",
		"--line-number", "--ignore-case", "--full-name")
	if opts.Mode == RegExpGrepMode {
		// No `--column` -- regexp mode does not support highlighting in the
		// current implementation as the length of the match is unknown from
		// `grep` but required for highlighting.
		// POSIX extended expressions only: PCRE has no bound on backtracking.
		cmd.AddArguments("--extended-regexp")
	} else {
		cmd.AddArguments("--fixed-strings", "--column")
	}

	cmd.AddOptionValues("--context", fmt.Sprint(opts.ContextLineNumber))

	if SupportGrepMaxCount {
		cmd.AddOptionValues("--max-count", fmt.Sprint(opts.MatchesPerFile))
	} else {
		log.Warn("git-grep: --max-count requires at least git 2.38")
	}

	words := []string{search}
	if opts.Mode == FixedAnyGrepMode {
		words = strings.Fields(search)
	}
	for _, word := range words {
		cmd.AddGitGrepExpression(word)
	}

	// pathspec
	includeLen := len(setting.Indexer.IncludePatterns)
	if len(opts.Filename) > 0 {
		includeLen = 1
	}
	files := make([]string, 0, len(setting.Indexer.ExcludePatterns)+includeLen)
	if len(opts.Filename) > 0 && len(setting.Indexer.IncludePatterns) > 0 {
		// if the both a global include pattern and the per search path is defined
		// we only include results where the path matches the globally set pattern
		// (eg, global pattern = "src/**" and path = "node_modules/")

		// FIXME: this is a bit too restrictive, and fails to consider cases where the
		// globally set include pattern refers to a file than a directory
		// (eg, global pattern = "**.go" and path = "modules/git")
		exprMatched := false
		for _, expr := range setting.Indexer.IncludePatterns {
			if expr.Match(opts.Filename) {
				files = append(files, ":(literal)"+opts.Filename)
				exprMatched = true
				break
			}
		}
		if !exprMatched {
			log.Warn("git-grep: filepath %s does not match any include pattern", opts.Filename)
		}
	} else if len(opts.Filename) > 0 {
		// if the path is only set we just include results that matches it
		files = append(files, ":(literal)"+opts.Filename)
	} else {
		// otherwise if global include patterns are set include results that strictly match them
		for _, expr := range setting.Indexer.IncludePatterns {
			files = append(files, ":"+expr.Pattern())
		}
	}
	for _, expr := range setting.Indexer.ExcludePatterns {
		files = append(files, ":^"+expr.Pattern())
	}
	cmd.AddDynamicArguments(opts.RefName).AddDashesAndList(files...)

	stderr := bytes.Buffer{}
	err = cmd.Run(&RunOpts{
		Timeout: time.Duration(setting.Git.Timeout.Grep) * time.Second,

		Dir:    repo.Path,
		Stdout: stdoutWriter,
		Stderr: &stderr,
		PipelineFunc: func(ctx context.Context, cancel context.CancelFunc) error {
			_ = stdoutWriter.Close()
			defer stdoutReader.Close()

			isInBlock := false
			scanner := bufio.NewReader(stdoutReader)
			var res *GrepResult
			read := 0
			for {
				if read > opts.MaxOutputBytes {
					incomplete = true
					cancel()
					break
				}
				line, err := readGrepLine(scanner, &read)
				if err != nil {
					if err == io.EOF {
						return nil
					}
					return err
				}

				if !isInBlock {
					if _ /* ref */, filename, ok := strings.Cut(line, ":"); ok {
						if len(results) >= opts.MaxResultLimit {
							incomplete = true
							cancel()
							break
						}
						isInBlock = true
						res = &GrepResult{Filename: filename}
						results = append(results, res)
					}
					continue
				}
				if line == "" {
					isInBlock = false
					continue
				}
				if line == "--" {
					continue
				}
				if lineNum, lineCode, ok := strings.Cut(line, "\x00"); ok {
					lineNumInt, _ := strconv.Atoi(lineNum)
					res.LineNumbers = append(res.LineNumbers, lineNumInt)
					// We support highlighting only when `--column` parameter is used.
					if lineCol, lineCode2, ok := strings.Cut(lineCode, "\x00"); ok {
						lineColInt, _ := strconv.Atoi(lineCol)
						start := min(max(lineColInt-1, 0), len(lineCode2))
						matchLen := len(lineCode2) - start
						for _, word := range words {
							if hasPrefixFold(lineCode2[start:], word) {
								matchLen = len(word)
								break
							}
						}
						res.HighlightedRanges = append(res.HighlightedRanges, [3]int{
							len(res.LineCodes),
							start,
							start + matchLen,
						})
						res.LineCodes = append(res.LineCodes, lineCode2)
						continue
					}
					res.LineCodes = append(res.LineCodes, lineCode)
				}
			}
			return nil
		},
	})
	switch {
	case errors.Is(err, context.DeadlineExceeded): // the timeout: keep what was found
		return results, true, nil
	case incomplete && IsErrorExitCode(err, -1): // killed by a limit above
		return results, true, nil
	case IsErrorExitCode(err, 1): // no match; stderr may hold a warning (an ambiguous ref name)
		return nil, false, nil
	case err != nil && !errors.Is(err, context.Canceled):
		return nil, false, fmt.Errorf("unable to run git grep: %w, stderr: %s", err, stderr.String())
	}
	return results, incomplete, nil
}

// GrepRefCommit resolves the branch, tag or commit ID a search runs at. Anything else (revision syntax,
// names that read as options) is not found, so the commit ID is all that reaches git grep.
func GrepRefCommit(repo *Repository, ref string) (*Commit, error) {
	if ref == "" || strings.HasPrefix(ref, "-") || !IsValidRefPattern(ref) {
		return nil, ErrNotExist{ID: ref}
	}
	commit, err := repo.GetBranchCommit(ref)
	if IsErrNotExist(err) {
		commit, err = repo.GetTagCommit(ref)
	}
	if IsErrNotExist(err) && sha256Pattern.MatchString(ref) {
		commit, err = repo.GetCommit(ref)
	}
	return commit, err
}
