// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPushFact(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	commit := func(name, content, message string) string {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
		run("add", ".")
		run("commit", "-m", message)
		return run("rev-parse", "HEAD")
	}
	run("init", "-b", "main")
	first := commit("a.txt", "one", "first")
	run("checkout", "--detach")
	// a file name with a colon first, like the lines with the modes and IDs
	second := commit(":a b.txt", "12345", "second")
	third := commit("c.txt", "123", "third")
	run("checkout", "main") // a detached HEAD counts as a ref

	read := func(t *testing.T, f PushFact) string {
		t.Helper()
		var out []byte
		require.NoError(t, f.Read(t.Context(), dir, nil, func(r io.Reader) (err error) {
			out, err = io.ReadAll(r)
			return err
		}))
		return string(out)
	}

	t.Run("forced", func(t *testing.T) {
		assert.Empty(t, read(t, PushFact{Kind: PushFactForced, Old: first, New: third}))
		assert.Equal(t, third+"\n", read(t, PushFact{Kind: PushFactForced, Old: third, New: first}))
	})
	t.Run("raw", func(t *testing.T) {
		for _, old := range []string{first, ""} {
			out := read(t, PushFact{Kind: PushFactRaw, Old: old, New: third})
			assert.True(t, strings.HasPrefix(out, third+" commit "), out)
			assert.Contains(t, out, "\n"+second+" commit ")
			assert.NotContains(t, out, first+" commit ")
		}
		assert.Empty(t, read(t, PushFact{Kind: PushFactRaw, New: first}), "already on a branch")
	})
	t.Run("changed", func(t *testing.T) {
		assert.Equal(t, ":a b.txt\nc.txt\n", read(t, PushFact{Kind: PushFactChanged, Old: first, New: third}))
		assert.Equal(t, ":a b.txt\na.txt\nc.txt\n", read(t, PushFact{Kind: PushFactChanged, New: third}))
	})
	t.Run("commits", func(t *testing.T) {
		assert.Equal(t, third+"\x00a@example.com\x00third\n\x00"+second+"\x00a@example.com\x00second\n\x00",
			read(t, PushFact{Kind: PushFactCommits, New: third, Max: 10}))
		assert.Equal(t, third+"\x00a@example.com\x00third\n\x00", read(t, PushFact{Kind: PushFactCommits, New: third, Max: 1}))
		assert.Equal(t, third+"\x00a@example.com\x00third\n\x00", read(t, PushFact{Kind: PushFactCommits, New: third, Not: []string{second}, Max: 10}))
	})
	t.Run("files", func(t *testing.T) {
		for _, sizes := range []bool{false, true} {
			got := map[string]string{}
			require.NoError(t, PushFact{Kind: PushFactFiles, New: third, Max: 10, Sizes: sizes}.Read(t.Context(), dir, nil, func(r io.Reader) error {
				rd := bufio.NewReader(r)
				blobs := map[string]string{}
				if err := ReadDiffTree(rd, func(commit, path, blob string) error {
					got[path] = commit
					blobs[blob] = path
					return nil
				}); err != nil {
					return err
				}
				rest, err := io.ReadAll(rd)
				if !sizes {
					assert.Empty(t, rest)
					return err
				}
				bySize := map[string]string{}
				for line := range strings.Lines(string(rest)) {
					id, size, _ := strings.Cut(strings.TrimSpace(line), " ")
					bySize[blobs[id]] = size
				}
				assert.Equal(t, map[string]string{":a b.txt": "5", "c.txt": "3"}, bySize)
				return err
			}))
			assert.Equal(t, map[string]string{":a b.txt": second, "c.txt": third}, got)
		}
		assert.Empty(t, read(t, PushFact{Kind: PushFactFiles, New: first, Max: 10, Sizes: true}))
	})
	t.Run("failures", func(t *testing.T) {
		for _, f := range []PushFact{
			{Kind: PushFactForced, Old: first, New: strings.Repeat("1", 40)},
			{Kind: PushFactRaw, New: strings.Repeat("1", 40)},
			{Kind: PushFactChanged, Old: "--output=x", New: third},
			{Kind: PushFactFiles, New: strings.Repeat("1", 40), Max: 1, Sizes: true},
			{Kind: "gc", New: third},
		} {
			err := f.Read(t.Context(), dir, nil, func(r io.Reader) error {
				_, err := io.ReadAll(r)
				return err
			})
			require.Error(t, err, "%+v", f)
		}
		// a reader that stops early ends git and keeps its own error
		stopped := errors.New("stopped")
		for _, kind := range []string{PushFactCommits, PushFactFiles} {
			require.ErrorIs(t, PushFact{Kind: kind, New: third, Max: 10, Sizes: true}.Read(t.Context(), dir, nil, func(io.Reader) error { return stopped }), stopped)
		}
	})
	t.Run("equal", func(t *testing.T) {
		f := PushFact{Kind: PushFactCommits, New: third, Max: 10}
		assert.True(t, f.Equal(PushFact{Kind: PushFactCommits, New: third, Not: []string{}, Max: 10}))
		assert.False(t, f.Equal(PushFact{Kind: PushFactCommits, New: second, Max: 10}))
		assert.False(t, f.Equal(PushFact{Kind: PushFactCommits, New: third, Not: []string{first}, Max: 10}))
	})
}
