// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetBlame(t *testing.T) {
	// what GetBlame gives also comes whole through WriteBlame and ReadBlame, and nothing less does
	roundTrip := func(t *testing.T, repo *Repository, commitID, treePath string, opts BlameOptions) *Blame {
		t.Helper()
		var out bytes.Buffer
		require.NoError(t, repo.WriteBlame(t.Context(), commitID, treePath, opts, &out))
		b, err := ReadBlame(repo, bytes.NewReader(out.Bytes()))
		require.NoError(t, err)
		for n := range out.Len() {
			_, err := ReadBlame(repo, bytes.NewReader(out.Bytes()[:n]))
			require.Error(t, err, "cut off after %d of %d bytes", n, out.Len())
		}
		broken := errors.New("pod failed")
		_, err = ReadBlame(repo, io.MultiReader(bytes.NewReader(out.Bytes()), iotestErrReader{broken}))
		require.ErrorIs(t, err, broken, "an error after the answer")
		return b
	}

	t.Run(".git-blame-ignore-revs", func(t *testing.T) {
		repo, err := OpenRepository(t.Context(), "./tests/repos/repo6_blame")
		require.NoError(t, err)
		defer repo.Close()
		const commitID = "544d8f7a3b15927cddf2299b4b562d6ebd71b6a7"
		const first = "af7486bd54cfc39eea97207ca666aa69c9d6df93"
		for _, bypass := range []bool{false, true} {
			b := roundTrip(t, repo, commitID, "blame.txt", BlameOptions{NoIgnoreRevs: bypass, MaxSize: 1 << 20})
			assert.Equal(t, !bypass, b.UsesIgnoreRevs)
			assert.False(t, b.FaultyIgnoreRevsFile)
			parts, err := b.Parts()
			require.NoError(t, err)
			want := []*BlamePart{{Sha: first, Lines: []string{"line", "line", "changed line", "line", "line", ""}}}
			if bypass {
				want = []*BlamePart{
					{Sha: first, Lines: []string{"line", "line"}},
					{Sha: "45fb6cbc12f970b04eacd5cd4165edd11c8d7376", Lines: []string{"changed line"}, PreviousSha: first, PreviousPath: "blame.txt"},
					{Sha: first, Lines: []string{"line", "line", ""}},
				}
			}
			assert.Equal(t, want, parts)
			for _, p := range parts {
				require.NotNil(t, b.Commit(p.Sha), "each commit named comes with it")
				assert.Equal(t, p.Sha, b.Commit(p.Sha).ID.String())
			}
			assert.Equal(t, int64(len("line\nline\nchanged line\nline\nline\n\n")), b.Size)
		}
	})

	var s strings.Builder
	s.WriteString("commit refs/heads/main\nmark :1\ncommitter T\xe9ster <t@example.com> 1700000000 +0200\ndata 6\nfirst\n" +
		"M 100644 inline a.txt\ndata 12\none\ntwo\r\nend\nM 100644 inline d/b.txt\ndata 2\nb\n" +
		"M 100644 inline .gitattributes\ndata 30\na.txt linguist-language=Go x\n\n" +
		"M 120000 inline link\ndata 5\na.txt\nM 100644 inline empty\ndata 0\n\n" +
		"commit refs/heads/main\nmark :2\ncommitter T <t@example.com> 1700000100 +0200\ndata 7\nsecond\nfrom :1\n" +
		"M 100644 inline a.txt\ndata 12\none\nTWO\r\nend\nM 100644 inline .git-blame-ignore-revs\ndata 10\nnot a rev\n\n")
	dir := t.TempDir()
	require.NoError(t, InitRepository(t.Context(), dir, true, Sha1ObjectFormat.Name()))
	_, _, runErr := NewCommand(t.Context(), "fast-import", "--quiet").RunStdString(&RunOpts{Dir: dir, Stdin: strings.NewReader(s.String())})
	require.NoError(t, runErr)
	repo, err := OpenRepository(t.Context(), dir)
	require.NoError(t, err)
	defer repo.Close()
	head, err := repo.GetBranchCommitID("main")
	require.NoError(t, err)
	opts := BlameOptions{MaxSize: 1 << 20}

	t.Run("a faulty .git-blame-ignore-revs is left out", func(t *testing.T) {
		b := roundTrip(t, repo, head, "a.txt", opts)
		assert.False(t, b.UsesIgnoreRevs)
		assert.True(t, b.FaultyIgnoreRevsFile)
		assert.Equal(t, "Go", b.Language)
		parts, err := b.Parts()
		require.NoError(t, err)
		require.Len(t, parts, 3)
		assert.Equal(t, []string{"TWO"}, parts[1].Lines, "the page drops the CR of a CRLF, as it did")
		assert.Equal(t, parts[0].Sha, parts[1].PreviousSha)
		assert.Equal(t, "first", b.Commit(parts[0].Sha).Summary())
		assert.Equal(t, "T\xe9ster", b.Commit(parts[0].Sha).Committer.Name, "not UTF-8, as git has it")
	})

	t.Run("what isn't blamed", func(t *testing.T) {
		b := roundTrip(t, repo, head, "d", opts)
		assert.Equal(t, EntryModeTree, b.Mode)
		assert.Nil(t, b.Porcelain)

		b = roundTrip(t, repo, head, "a.txt", BlameOptions{MaxSize: 12})
		assert.EqualValues(t, 12, b.Size)
		assert.Nil(t, b.Porcelain, "too large")

		b = roundTrip(t, repo, head, "link", BlameOptions{MaxSize: 1 << 20, From: 1, To: 10})
		assert.Equal(t, EntryModeSymlink, b.Mode)
		assert.Nil(t, b.Porcelain, "a range only of a file")

		b = roundTrip(t, repo, head, "empty", opts)
		assert.Empty(t, b.Porcelain)
		parts, err := b.Parts()
		require.NoError(t, err)
		assert.Empty(t, parts)

		_, err = repo.GetBlame(t.Context(), head, "none", opts)
		assert.True(t, IsErrNotExist(err))
		_, err = repo.GetBlame(t.Context(), strings.Repeat("0", 40), "a.txt", opts)
		assert.True(t, IsErrNotExist(err))
	})

	t.Run("a range", func(t *testing.T) {
		b := roundTrip(t, repo, head, "a.txt", BlameOptions{NoIgnoreRevs: true, MaxSize: 1 << 20, From: 2, To: 100})
		assert.Equal(t, 3, b.TotalLines)
		assert.Nil(t, b.Commit(head), "the API takes the commits from the blame")
		lines, commits, err := b.Lines()
		require.NoError(t, err)
		assert.Equal(t, []BlameLine{{SHA: head, Line: 2, Content: "TWO\r"}, {SHA: lines[1].SHA, Line: 3, Content: "end"}}, lines)
		require.Len(t, commits, 2)
		assert.Equal(t, "second", commits[0].Summary)

		b = roundTrip(t, repo, head, "a.txt", BlameOptions{NoIgnoreRevs: true, MaxSize: 1 << 20, From: 4, To: 100})
		assert.Equal(t, 3, b.TotalLines)
		assert.Nil(t, b.Porcelain, "past the end")
	})
}

type iotestErrReader struct{ err error }

func (r iotestErrReader) Read([]byte) (int, error) { return 0, r.err }
