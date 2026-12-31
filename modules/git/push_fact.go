// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// The kinds of facts about pushed commits that the checks of a push need (docs/git-pods.md, "Checks of a push").
const (
	PushFactForced  = "forced"  // a commit of Old that New doesn't have, if any: the update drops commits
	PushFactRaw     = "raw"     // the raw commits (git cat-file --batch) between Old and New, or not on any ref yet without Old
	PushFactChanged = "changed" // the paths that differ between Old (nothing without it) and New, one per line
	PushFactCommits = "commits" // ID, author email and message of the first Max commits of New on no branch yet, NUL-separated
	PushFactFiles   = "files"   // git diff-tree -z of these commits; with Sizes an empty field and the size of each blob follow
)

// PushFact is one question about the commits of a push. The answer comes from git where the pushed commits are: in the
// main instance, or in the hook when that runs in a Git pod.
type PushFact struct {
	Kind  string
	Old   string `json:",omitempty"` // empty: the push creates the ref
	New   string
	Not   []string `json:",omitempty"` // PushFactCommits, PushFactFiles: without these commits and their history
	Max   int      `json:",omitempty"` // PushFactCommits, PushFactFiles: at most this many commits
	Sizes bool     `json:",omitempty"` // PushFactFiles
}

// Equal reports whether o asks the same question.
func (f PushFact) Equal(o PushFact) bool {
	return f.Kind == o.Kind && f.Old == o.Old && f.New == o.New && slices.Equal(f.Not, o.Not) && f.Max == o.Max && f.Sizes == o.Sizes
}

// Read asks git in the repository dir and gives its answer to read, which must read it to its end unless it fails. A
// failure of git is a read error, so an answer cut short is never taken for a whole one.
func (f PushFact) Read(ctx context.Context, dir string, env []string, read func(io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return pipe(cancel, func(w io.Writer) error { return f.write(ctx, dir, env, w) }, read)
}

// pipe runs write and read at the same time, the output of one as the input of the other, until both have returned.
func pipe(stop func(), write func(io.Writer) error, read func(io.Reader) error) error {
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.CloseWithError(write(w))
	}()
	err := read(r)
	stop()
	_ = r.Close()
	<-done
	return err
}

func (f PushFact) write(ctx context.Context, dir string, env []string, w io.Writer) error {
	run := func(cmd *Command, stdin io.Reader, w io.Writer) error {
		var stderr bytes.Buffer
		if err := cmd.Run(&RunOpts{Dir: dir, Env: env, Stdin: stdin, Stdout: w, Stderr: &stderr}); err != nil {
			return ConcatenateError(err, stderr.String())
		}
		return nil
	}
	newCommits := func(cmd *Command) *Command {
		cmd.AddOptionFormat("--max-count=%d", f.Max).AddDynamicArguments(f.New)
		for _, id := range f.Not {
			cmd.AddDynamicArguments("^" + id)
		}
		return cmd.AddArguments("--not", "--branches")
	}

	switch f.Kind {
	case PushFactForced:
		return run(NewCommand(ctx, "rev-list", "--max-count=1").AddDynamicArguments(f.Old, "^"+f.New), nil, w)

	case PushFactRaw:
		list := NewCommand(ctx, "rev-list")
		if f.Old == "" {
			// the commits on no branch or tag yet: only the ones the push brings
			list.AddDynamicArguments(f.New).AddArguments("--not", "--all")
		} else {
			list.AddDynamicArguments(f.Old + "..." + f.New)
		}
		var ids bytes.Buffer
		if err := run(list, nil, &ids); err != nil || ids.Len() == 0 {
			return err
		}
		return run(NewCommand(ctx, "cat-file", "--batch"), &ids, w)

	case PushFactChanged:
		old := f.Old
		if old == "" {
			// a new branch: all of its files are changes
			id, err := NewIDFromString(f.New)
			if err != nil {
				return err
			}
			old = id.Type().EmptyTree().String()
		}
		return run(NewCommand(ctx, "diff", "--name-only").AddDynamicArguments(old, f.New), nil, w)

	case PushFactCommits:
		return run(newCommits(NewCommand(ctx, "log", "-z", "--format=%H%x00%ae%x00%B")), nil, w)

	case PushFactFiles:
		var ids bytes.Buffer
		if err := run(newCommits(NewCommand(ctx, "rev-list")), nil, &ids); err != nil || ids.Len() == 0 {
			return err
		}
		// merges are compared with their first parent, so a merge that brings in a file itself shows it
		diffTree := NewCommand(ctx, "diff-tree", "--stdin", "-r", "-z", "--root", "--no-renames", "--diff-filter=d", "--diff-merges=first-parent")
		if !f.Sizes {
			return run(diffTree, &ids, w)
		}
		var blobs bytes.Buffer
		err := pipe(func() {}, func(w io.Writer) error { return run(diffTree, &ids, w) }, func(r io.Reader) error {
			seen := map[string]bool{}
			return ReadDiffTree(bufio.NewReader(io.TeeReader(r, w)), func(_, _, blob string) error {
				if blob != "" && !seen[blob] {
					seen[blob] = true
					blobs.WriteString(blob + "\n")
				}
				return nil
			})
		})
		if err != nil || blobs.Len() == 0 {
			return err
		}
		if _, err := w.Write([]byte{0}); err != nil {
			return err
		}
		return run(NewCommand(ctx, "cat-file", "--batch-check=%(objectname) %(objectsize)"), &blobs, w)
	}
	return fmt.Errorf("unknown push fact %q", f.Kind)
}

// ReadDiffTree reads the output of `git diff-tree --stdin -z` (a commit ID, then pairs of ":modes ids status" and a
// path) up to its end or an empty field, and gives each file to file; blob is empty for a submodule.
func ReadDiffTree(r *bufio.Reader, file func(commit, path, blob string) error) error {
	var commit string
	for {
		field, err := r.ReadString(0)
		if err != nil {
			if errors.Is(err, io.EOF) && field == "" {
				return nil
			}
			return fmt.Errorf("unexpected git diff-tree output: %w", err)
		}
		field = strings.TrimSuffix(field, "\x00")
		if field == "" {
			return nil
		}
		if !strings.HasPrefix(field, ":") {
			commit = field
			continue
		}
		// :<old mode> <new mode> <old id> <new id> <status>
		meta := strings.Fields(field)
		path, err := r.ReadString(0)
		if err != nil {
			return fmt.Errorf("unexpected git diff-tree output: %w", err)
		}
		if len(meta) != 5 || commit == "" {
			return fmt.Errorf("unexpected git diff-tree output %q", field)
		}
		blob := meta[3]
		if meta[1] == "160000" { // a submodule
			blob = ""
		}
		if err := file(commit, strings.TrimSuffix(path, "\x00"), blob); err != nil {
			return err
		}
	}
}

// ReadPathLines reads paths one per line, such as from `git diff --name-only`.
func ReadPathLines(r io.Reader) ([]string, error) {
	paths := make([]string, 0, 32)
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		if path := strings.TrimSpace(scanner.Text()); path != "" {
			paths = append(paths, path)
		}
	}
	return paths, scanner.Err()
}
