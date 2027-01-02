// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// historyTestRepo builds a repository of 2000 commits on main with git fast-import and returns it with the commit ID
// of each mark (mark k = commit k):
//   - every commit changes counter.txt;
//   - old.txt is created by commit 1, changed by 100, 200, … 900 and renamed to new.txt by 1000, which is changed by
//     1100, 1200, … 2000;
//   - blame.txt has 5 lines from commit 1, line 3 changed by commit 1500;
//   - side branches off commit 1000 (mark 2001), lonely is an unrelated root (mark 2002).
func historyTestRepo(t *testing.T) (*Repository, map[int]string) {
	var s strings.Builder
	file := func(name, content string) {
		fmt.Fprintf(&s, "M 100644 inline %s\ndata %d\n%s\n", name, len(content), content)
	}
	commit := func(ref string, mark, from int) {
		msg := "commit " + strconv.Itoa(mark)
		fmt.Fprintf(&s, "commit %s\nmark :%d\ncommitter Tester <tester@example.com> %d +0200\ndata %d\n%s\n", ref, mark, 1700000000+mark, len(msg), msg)
		if from > 0 {
			fmt.Fprintf(&s, "from :%d\n", from)
		}
	}
	blame := []string{"one", "two", "three", "four", "five"}
	for k := 1; k <= 2000; k++ {
		commit("refs/heads/main", k, k-1)
		file("counter.txt", fmt.Sprintf("%d\n", k))
		switch {
		case k == 1:
			file("old.txt", "v1\n")
			file("blame.txt", strings.Join(blame, "\n")+"\n")
		case k == 1000:
			s.WriteString("D old.txt\n")
			file("new.txt", "v900\n")
		case k%100 == 0 && k < 1000:
			file("old.txt", fmt.Sprintf("v%d\n", k))
		case k%100 == 0:
			file("new.txt", fmt.Sprintf("w%d\n", k))
		}
		if k == 1500 {
			blame[2] = "THREE"
			file("blame.txt", strings.Join(blame, "\n")+"\n")
		}
	}
	commit("refs/heads/side", 2001, 1000)
	file("side.txt", "side\n")
	commit("refs/heads/lonely", 2002, 0)
	file("lonely.txt", "lonely\n")

	dir := t.TempDir()
	require.NoError(t, InitRepository(t.Context(), dir, true, Sha1ObjectFormat.Name()))
	marks := filepath.Join(t.TempDir(), "marks")
	_, _, runErr := NewCommand(t.Context(), "fast-import", "--quiet").AddOptionFormat("--export-marks=%s", marks).
		RunStdString(&RunOpts{Dir: dir, Stdin: strings.NewReader(s.String())})
	require.NoError(t, runErr)

	data, err := os.ReadFile(marks)
	require.NoError(t, err)
	ids := map[int]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		mark, id, _ := strings.Cut(strings.TrimPrefix(line, ":"), " ")
		n, err := strconv.Atoi(mark)
		require.NoError(t, err)
		ids[n] = id
	}
	repo, err := OpenRepository(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { repo.Close() })
	return repo, ids
}

func TestHistoryQueries(t *testing.T) {
	repo, ids := historyTestRepo(t)
	main := ids[2000]

	t.Run("follow", func(t *testing.T) {
		// commits of new.txt across the rename, newest first
		var want []string
		for k := 2000; k >= 100; k -= 100 {
			want = append(want, ids[k])
		}
		want = append(want, ids[1])
		require.Len(t, want, 21)

		shas := func(commits []*Commit) []string {
			r := []string{}
			for _, c := range commits {
				r = append(r, c.ID.String())
			}
			return r
		}
		for _, tc := range []struct {
			skip, limit int
			more        bool
		}{
			{0, 5, true},
			{16, 5, false}, // exactly the rest: no more
			{15, 5, true},
			{20, 5, false},
			{21, 5, false},
			{0, 50, false},
		} {
			commits, more, err := repo.CommitsByFileFollow(main, "new.txt", tc.skip, tc.limit)
			require.NoError(t, err)
			end := min(tc.skip+tc.limit, len(want))
			assert.Equal(t, want[min(tc.skip, len(want)):end], shas(commits), "skip %d", tc.skip)
			assert.Equal(t, tc.more, more, "skip %d", tc.skip)
		}

		// without --follow the history stops at the rename
		commits, err := repo.CommitsByFileAndRange(CommitsByFileAndRangeOptions{Revision: main, File: "new.txt", Page: 1, PageSize: 50})
		require.NoError(t, err)
		assert.Equal(t, want[:11], shas(commits))

		// the page size decides the skip
		commits, err = repo.CommitsByFileAndRange(CommitsByFileAndRangeOptions{Revision: main, File: "new.txt", Page: 2, PageSize: 3})
		require.NoError(t, err)
		assert.Equal(t, want[3:6], shas(commits))

		_, _, err = repo.CommitsByFileFollow("0000000000000000000000000000000000000001", "new.txt", 0, 5)
		require.Error(t, err)

		// the path is literal: pathspec magic and globs match no file of that name
		for _, p := range []string{"*.txt", ":/", ":(icase)NEW.TXT", ":(exclude)new.txt", "new.tx?", "-new.txt"} {
			commits, more, err := repo.CommitsByFileFollow(main, p, 0, 5)
			require.NoError(t, err, p)
			assert.Empty(t, commits, p)
			assert.False(t, more, p)
		}
	})

	t.Run("control characters in a ref", func(t *testing.T) {
		_, err := repo.GetCommit("main\n" + main)
		assert.True(t, IsErrNotExist(err), "%v", err)
		commit, err := repo.GetCommit("main")
		require.NoError(t, err, "the batch is still in step")
		assert.Equal(t, main, commit.ID.String())
	})

	t.Run("ancestry", func(t *testing.T) {
		for _, tc := range []struct {
			a, b string
			want bool
		}{
			{ids[1000], main, true},
			{main, ids[1000], false},
			{main, main, true},
			{ids[2001], main, false},
			{ids[2002], main, false},
		} {
			is, err := repo.IsAncestor(tc.a, tc.b)
			require.NoError(t, err)
			assert.Equal(t, tc.want, is)
		}
		_, err := repo.IsAncestor("0000000000000000000000000000000000000001", main)
		require.Error(t, err)
	})

	t.Run("merge base", func(t *testing.T) {
		base, err := repo.MergeBaseOf(main, ids[2001])
		require.NoError(t, err)
		assert.Equal(t, ids[1000], base)

		base, err = repo.MergeBaseOf(main, ids[2002])
		require.NoError(t, err)
		assert.Empty(t, base)
	})

	t.Run("blame", func(t *testing.T) {
		b, err := repo.GetBlame(t.Context(), main, "blame.txt", BlameOptions{NoIgnoreRevs: true, MaxSize: 1 << 20, From: 2, To: 4})
		require.NoError(t, err)
		assert.Equal(t, 5, b.TotalLines)
		lines, commits, err := b.Lines()
		require.NoError(t, err)
		assert.Equal(t, []BlameLine{
			{SHA: ids[1], Line: 2, Content: "two"},
			{SHA: ids[1500], Line: 3, Content: "THREE"},
			{SHA: ids[1], Line: 4, Content: "four"},
		}, lines)
		require.Len(t, commits, 2)
		assert.Equal(t, ids[1], commits[0].SHA)
		assert.True(t, commits[0].Boundary)
		assert.Equal(t, ids[1500], commits[1].SHA)
		assert.Equal(t, "commit 1500", commits[1].Summary)
		assert.Equal(t, "Tester", commits[1].Author)
		assert.Equal(t, "tester@example.com", commits[1].AuthorMail)
		assert.EqualValues(t, 1700001500, commits[1].AuthorTime)
		assert.Equal(t, "+0200", commits[1].AuthorTZ)
		assert.Equal(t, "blame.txt", commits[1].Filename)
		assert.Equal(t, ids[1499], commits[1].PreviousSHA)
		assert.Equal(t, "blame.txt", commits[1].PreviousPath)

		b, err = repo.GetBlame(t.Context(), main, "blame.txt", BlameOptions{NoIgnoreRevs: true, MaxSize: 1 << 20, From: 6, To: 7})
		require.NoError(t, err)
		assert.Nil(t, b.Porcelain, "past the end")
	})
}

func TestParseBlamePorcelain(t *testing.T) {
	sha := strings.Repeat("a", 40)
	lines, commits, err := parseBlamePorcelain([]byte(sha + " 1 7 2\nauthor A B\nsummary s\nfilename f t.txt\n\tx\n" + sha + " 2 8\n\t\n"))
	require.NoError(t, err)
	assert.Equal(t, []BlameLine{{SHA: sha, Line: 7, Content: "x"}, {SHA: sha, Line: 8, Content: ""}}, lines)
	assert.Equal(t, []*BlameCommitInfo{{SHA: sha, Author: "A B", Summary: "s", Filename: "f t.txt"}}, commits)

	// git C-quotes paths with special or non-ASCII characters
	_, commits, err = parseBlamePorcelain([]byte(sha + " 1 1 1\nfilename \"\\303\\244.txt\"\nprevious " + sha + " \"a\\tb\"\n\tx\n"))
	require.NoError(t, err)
	assert.Equal(t, "ä.txt", commits[0].Filename)
	assert.Equal(t, "a\tb", commits[0].PreviousPath)

	_, _, err = parseBlamePorcelain([]byte("\tno header\n"))
	require.Error(t, err)
}
