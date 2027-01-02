// Copyright 2027 The gitdepo Authors. All rights reserved.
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

func TestGetCommitList(t *testing.T) {
	repo, err := OpenRepository(t.Context(), "./tests/repos/repo1_bare")
	require.NoError(t, err)
	defer repo.Close()
	head, err := repo.GetBranchCommit("master")
	require.NoError(t, err)
	id := head.ID.String()

	// what GetCommitList gives also comes whole through WriteCommitList and ReadCommitList, and nothing less does
	list := func(t *testing.T, opts CommitListOptions) *CommitList {
		t.Helper()
		var out bytes.Buffer
		require.NoError(t, repo.WriteCommitList(t.Context(), opts, &out))
		l, err := ReadCommitList(repo, bytes.NewReader(out.Bytes()))
		require.NoError(t, err)
		for _, n := range []int{0, 1, out.Len() / 2, out.Len() - 1} {
			_, err := ReadCommitList(repo, bytes.NewReader(out.Bytes()[:n]))
			require.Error(t, err, "cut off after %d of %d bytes", n, out.Len())
		}
		broken := errors.New("pod failed")
		_, err = ReadCommitList(repo, io.MultiReader(bytes.NewReader(out.Bytes()), iotestErrReader{broken}))
		require.ErrorIs(t, err, broken, "an error after the answer")
		return l
	}
	ids := func(commits []*Commit) []string {
		got := make([]string, len(commits))
		for i, c := range commits {
			got[i] = c.ID.String()
		}
		return got
	}

	t.Run("a page of the history", func(t *testing.T) {
		total, err := head.CommitsCount()
		require.NoError(t, err)
		want, err := head.CommitsByRange(2, 2, "")
		require.NoError(t, err)
		l := list(t, CommitListOptions{Commit: id, Skip: 2, Limit: 2, Count: true, History: true, Stat: true, Files: true})
		assert.Equal(t, ids(want), l.IDs)
		assert.Equal(t, ids(want), ids(l.Commits()))
		assert.Equal(t, total, l.Total)
		assert.Equal(t, total, l.History)
		require.Len(t, l.Stats, 2)
		require.Len(t, l.Files, 2)
		for i, c := range want {
			assert.Equal(t, c.CommitMessage, l.Commits()[i].CommitMessage)
			_, additions, deletions, err := repo.GetCommitShortStat(c.ID.String())
			require.NoError(t, err)
			assert.Equal(t, CommitStat{additions, deletions}, l.Stats[i])
		}

		past := list(t, CommitListOptions{Commit: id, Skip: int(total), Limit: 2, Count: true})
		assert.Empty(t, past.IDs)
		assert.Equal(t, total, past.Total)
		assert.Zero(t, past.History)
	})

	t.Run("without the commits of another", func(t *testing.T) {
		older, err := head.CommitsByRange(1, 3, "")
		require.NoError(t, err)
		not := older[2].ID.String()
		l := list(t, CommitListOptions{Commit: id, Not: not, Limit: 10, Count: true})
		assert.Equal(t, ids(older[:2]), l.IDs)
		assert.EqualValues(t, 2, l.Total)
	})

	t.Run("of a file", func(t *testing.T) {
		total, err := repo.FileCommitsCount(id, "file1.txt")
		require.NoError(t, err)
		require.Positive(t, total)
		want, err := repo.CommitsByFileAndRange(CommitsByFileAndRangeOptions{Revision: id, File: "file1.txt", Page: 1})
		require.NoError(t, err)
		l := list(t, CommitListOptions{Commit: id, Path: "file1.txt", Limit: 50, Count: true, Renames: true})
		assert.Equal(t, ids(want), l.IDs)
		assert.Equal(t, total, l.Total)

		none := list(t, CommitListOptions{Commit: id, Path: "no such file", Limit: 50, Count: true})
		assert.Empty(t, none.IDs)
		assert.Zero(t, none.Total)

		followed, more, err := repo.CommitsByFileFollow(id, "file1.txt", 0, 1)
		require.NoError(t, err)
		l = list(t, CommitListOptions{Commit: id, Path: "file1.txt", Follow: true, Limit: 1})
		assert.Equal(t, ids(followed), l.IDs)
		assert.Equal(t, more, l.More)
	})

	t.Run("a search", func(t *testing.T) {
		query := strings.Fields(head.Summary())[0]
		want, err := head.SearchCommits(NewSearchCommitsOptions(query, false))
		require.NoError(t, err)
		require.NotEmpty(t, want)
		l := list(t, CommitListOptions{Commit: id, Query: query})
		assert.Equal(t, ids(want), l.IDs)
		assert.Empty(t, list(t, CommitListOptions{Commit: id, Query: "zzznosuchwordzzz"}).IDs)
	})

	t.Run("no such commit", func(t *testing.T) {
		_, err := repo.GetCommitList(t.Context(), CommitListOptions{Commit: strings.Repeat("1", 40), Limit: 1})
		assert.True(t, IsErrNotExist(err), err)
		tree := head.Tree.ID.String()
		_, err = repo.GetCommitList(t.Context(), CommitListOptions{Commit: tree, Limit: 1})
		require.Error(t, err)
	})
}

func TestHashWords(t *testing.T) {
	long := strings.Repeat("a", 40)
	assert.Equal(t, []string{"abcdef0", long, "1234567"},
		HashWords("see abcdef0 and "+long+", not abcdef (short), ABCDEF0 or "+strings.Repeat("b", 65), "abcdef0 again, 1234567."))
	assert.Empty(t, HashWords("nothing here", ""))

	var many strings.Builder
	for i := range MaxHashWords + 10 {
		many.WriteString(strings.Repeat("a", 7+i%50) + string(rune('0'+i%10)) + strings.Repeat("c", i/10%7) + " ")
	}
	assert.LessOrEqual(t, len(HashWords(many.String())), MaxHashWords)
}

func TestInstanceDefaultPublicGPGKey(t *testing.T) {
	// a commit that came without its repository is checked against the default signing key of the instance's git
	// config, which is the one of a repository whose own config sets none
	repo, err := OpenRepository(t.Context(), "./tests/repos/repo1_bare")
	require.NoError(t, err)
	defer repo.Close()
	want, err := repo.GetDefaultPublicGPGKey(true)
	require.NoError(t, err)
	got, err := (&Commit{}).GetRepositoryDefaultPublicGPGKey(false)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, want, got)
}
