// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrepSearch(t *testing.T) {
	repo, err := openRepositoryWithDefaultContext(filepath.Join(testReposDir, "language_stats_repo"))
	require.NoError(t, err)
	defer repo.Close()

	res, err := GrepSearch(t.Context(), repo, "public", GrepOptions{})
	require.NoError(t, err)
	assert.Equal(t, []*GrepResult{
		{
			Filename:    "java-hello/main.java",
			LineNumbers: []int{1, 3},
			LineCodes: []string{
				"public class HelloWorld",
				" public static void main(String[] args)",
			},
			HighlightedRanges: [][3]int{{0, 0, 6}, {1, 1, 7}},
		},
		{
			Filename:    "main.vendor.java",
			LineNumbers: []int{1, 3},
			LineCodes: []string{
				"public class HelloWorld",
				" public static void main(String[] args)",
			},
			HighlightedRanges: [][3]int{{0, 0, 6}, {1, 1, 7}},
		},
	}, res)

	res, err = GrepSearch(t.Context(), repo, "void", GrepOptions{MaxResultLimit: 1, ContextLineNumber: 2})
	require.NoError(t, err)
	assert.Equal(t, []*GrepResult{
		{
			Filename:    "java-hello/main.java",
			LineNumbers: []int{1, 2, 3, 4, 5},
			LineCodes: []string{
				"public class HelloWorld",
				"{",
				" public static void main(String[] args)",
				" {",
				"  System.out.println(\"Hello world!\");",
			},
			HighlightedRanges: [][3]int{{2, 15, 19}},
		},
	}, res)

	t.Run("Max count", func(t *testing.T) {
		if !SupportGrepMaxCount {
			t.Skip("Skipping, git grep --max-count is not supported")
			return
		}

		res, err = GrepSearch(t.Context(), repo, "world", GrepOptions{RefName: "95d3505f2db273e40be79f84416051ae85e9ea0d", MatchesPerFile: 1})
		require.NoError(t, err)
		assert.Equal(t, []*GrepResult{
			{
				Filename:          "i-am-a-python.p",
				LineNumbers:       []int{1},
				LineCodes:         []string{"## This is a simple file to do a hello world"},
				HighlightedRanges: [][3]int{{0, 39, 44}},
			},
			{
				Filename:          "java-hello/main.java",
				LineNumbers:       []int{1},
				LineCodes:         []string{"public class HelloWorld"},
				HighlightedRanges: [][3]int{{0, 18, 23}},
			},
			{
				Filename:          "main.vendor.java",
				LineNumbers:       []int{1},
				LineCodes:         []string{"public class HelloWorld"},
				HighlightedRanges: [][3]int{{0, 18, 23}},
			},
			{
				Filename:          "python-hello/hello.py",
				LineNumbers:       []int{1},
				LineCodes:         []string{"## This is a simple file to do a hello world"},
				HighlightedRanges: [][3]int{{0, 39, 44}},
			},
		}, res)

		res, err = GrepSearch(t.Context(), repo, "world", GrepOptions{
			MatchesPerFile: 1,
			Filename:       "java-hello/",
		})
		require.NoError(t, err)
		assert.Equal(t, []*GrepResult{
			{
				Filename:          "java-hello/main.java",
				LineNumbers:       []int{1},
				LineCodes:         []string{"public class HelloWorld"},
				HighlightedRanges: [][3]int{{0, 18, 23}},
			},
		}, res)
	})

	res, err = GrepSearch(t.Context(), repo, "no-such-content", GrepOptions{})
	require.NoError(t, err)
	assert.Empty(t, res)

	res, err = GrepSearch(t.Context(), &Repository{Path: "no-such-git-repo"}, "no-such-content", GrepOptions{})
	require.Error(t, err)
	assert.Empty(t, res)
}

func TestGrepDashesAreFine(t *testing.T) {
	tmpDir := t.TempDir()

	err := InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name())
	require.NoError(t, err)

	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "with-dashes"), []byte("--"), 0o666))
	require.NoError(t, os.WriteFile(path.Join(tmpDir, "without-dashes"), []byte(".."), 0o666))

	err = AddChanges(tmpDir, true)
	require.NoError(t, err)

	err = CommitChanges(tmpDir, CommitChangesOptions{Message: "Dashes are cool sometimes"})
	require.NoError(t, err)

	res, err := GrepSearch(t.Context(), gitRepo, "--", GrepOptions{})
	require.NoError(t, err)
	assert.Len(t, res, 1)
	assert.Equal(t, "with-dashes", res[0].Filename)
}

func TestGrepNoBinary(t *testing.T) {
	tmpDir := t.TempDir()

	err := InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name())
	require.NoError(t, err)

	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "BINARY"), []byte("I AM BINARY\n\x00\nYOU WON'T SEE ME"), 0o666))
	require.NoError(t, os.WriteFile(path.Join(tmpDir, "TEXT"), []byte("I AM NOT BINARY\nYOU WILL SEE ME"), 0o666))

	err = AddChanges(tmpDir, true)
	require.NoError(t, err)

	err = CommitChanges(tmpDir, CommitChangesOptions{Message: "Binary and text files"})
	require.NoError(t, err)

	res, err := GrepSearch(t.Context(), gitRepo, "BINARY", GrepOptions{})
	require.NoError(t, err)
	assert.Len(t, res, 1)
	assert.Equal(t, "TEXT", res[0].Filename)
}

func TestGrepLongFiles(t *testing.T) {
	tmpDir := t.TempDir()

	err := InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name())
	require.NoError(t, err)

	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "README.md"), bytes.Repeat([]byte{'a'}, 65*1024), 0o666))

	err = AddChanges(tmpDir, true)
	require.NoError(t, err)

	err = CommitChanges(tmpDir, CommitChangesOptions{Message: "Long file"})
	require.NoError(t, err)

	// a long line is found, but only its start is kept
	res, err := GrepSearch(t.Context(), gitRepo, "a", GrepOptions{})
	require.NoError(t, err)
	assert.Len(t, res, 1)
	assert.LessOrEqual(t, len(res[0].LineCodes[0]), grepMaxLineBytes)
	assert.Greater(t, len(res[0].LineCodes[0]), grepMaxLineBytes-16) // less the line number and column
}

func TestGrepLimits(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name()))
	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	// a line of multi-byte runes is cut at a rune start
	require.NoError(t, os.WriteFile(path.Join(tmpDir, "runes"), []byte("x"+strings.Repeat("é", 2000)), 0o666))
	for i := range 20 {
		require.NoError(t, os.WriteFile(path.Join(tmpDir, fmt.Sprintf("file%02d", i)), bytes.Repeat([]byte("needle\n"), 100), 0o666))
	}
	require.NoError(t, AddChanges(tmpDir, true))
	require.NoError(t, CommitChanges(tmpDir, CommitChangesOptions{Message: "fixtures"}))

	res, err := GrepSearch(t.Context(), gitRepo, "xé", GrepOptions{})
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.True(t, utf8.ValidString(res[0].LineCodes[0]))
	assert.LessOrEqual(t, len(res[0].LineCodes[0]), grepMaxLineBytes)

	res, incomplete, err := GrepSearchLimited(t.Context(), gitRepo, "needle", GrepOptions{MaxResultLimit: 3})
	require.NoError(t, err)
	assert.Len(t, res, 3)
	assert.True(t, incomplete)

	res, incomplete, err = GrepSearchLimited(t.Context(), gitRepo, "needle", GrepOptions{MaxResultLimit: 20})
	require.NoError(t, err)
	assert.Len(t, res, 20)
	assert.False(t, incomplete, "exactly the limit is complete")

	// the output limit stops reading early
	res, incomplete, err = GrepSearchLimited(t.Context(), gitRepo, "needle", GrepOptions{MaxResultLimit: 100, MatchesPerFile: 100, MaxOutputBytes: 2000})
	require.NoError(t, err)
	assert.NotEmpty(t, res)
	assert.Less(t, len(res), 20)
	assert.True(t, incomplete)
}

func TestGrepAmbiguousRef(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name()))
	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "README"), []byte("first\n"), 0o666))
	require.NoError(t, AddChanges(tmpDir, true))
	require.NoError(t, CommitChanges(tmpDir, CommitChangesOptions{Message: "first"}))
	require.NoError(t, gitRepo.CreateTag("amb", "HEAD"))
	require.NoError(t, os.WriteFile(path.Join(tmpDir, "README"), []byte("second\n"), 0o666))
	require.NoError(t, AddChanges(tmpDir, true))
	require.NoError(t, CommitChanges(tmpDir, CommitChangesOptions{Message: "second"}))
	require.NoError(t, gitRepo.CreateBranch("amb", "HEAD"))

	// git warns that the name is ambiguous: no match is still no match, not an error
	res, err := GrepSearch(t.Context(), gitRepo, "nothing", GrepOptions{RefName: "amb"})
	require.NoError(t, err)
	assert.Empty(t, res)
}

func TestGrepNoOptionInjection(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name()))
	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "README"), []byte("call --open-files-in-pager=x\nuse -P here\n"), 0o666))
	require.NoError(t, AddChanges(tmpDir, true))
	require.NoError(t, CommitChanges(tmpDir, CommitChangesOptions{Message: "fixtures"}))

	for _, mode := range []GrepMode{FixedGrepMode, FixedAnyGrepMode, RegExpGrepMode} {
		for _, q := range []string{"--open-files-in-pager=x", "-P"} {
			res, err := GrepSearch(t.Context(), gitRepo, q, GrepOptions{Mode: mode})
			require.NoError(t, err, "%s %v", q, mode)
			require.Len(t, res, 1, "%s %v", q, mode)
			assert.Equal(t, "README", res[0].Filename)
		}
	}

	// a ref that looks like an option is refused, never run
	_, err = GrepSearch(t.Context(), gitRepo, "x", GrepOptions{RefName: "--open-files-in-pager=touch"})
	require.Error(t, err)
}

func TestGrepRefs(t *testing.T) {
	tmpDir := t.TempDir()

	err := InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name())
	require.NoError(t, err)

	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "README.md"), []byte{'A'}, 0o666))
	require.NoError(t, AddChanges(tmpDir, true))

	err = CommitChanges(tmpDir, CommitChangesOptions{Message: "add A"})
	require.NoError(t, err)

	require.NoError(t, gitRepo.CreateTag("v1", "HEAD"))

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "README.md"), []byte{'A', 'B', 'C', 'D'}, 0o666))
	require.NoError(t, AddChanges(tmpDir, true))

	err = CommitChanges(tmpDir, CommitChangesOptions{Message: "add BCD"})
	require.NoError(t, err)

	res, err := GrepSearch(t.Context(), gitRepo, "a", GrepOptions{RefName: "v1"})
	require.NoError(t, err)
	assert.Len(t, res, 1)
	assert.Equal(t, "A", res[0].LineCodes[0])
}

func TestGrepCanHazRegexOnDemand(t *testing.T) {
	tmpDir := t.TempDir()

	err := InitRepository(DefaultContext, tmpDir, false, Sha1ObjectFormat.Name())
	require.NoError(t, err)

	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, os.WriteFile(path.Join(tmpDir, "matching"), []byte("It's a match!"), 0o666))
	require.NoError(t, os.WriteFile(path.Join(tmpDir, "not-matching"), []byte("Orisitamatch?"), 0o666))

	err = AddChanges(tmpDir, true)
	require.NoError(t, err)

	err = CommitChanges(tmpDir, CommitChangesOptions{Message: "Add fixtures for regexp test"})
	require.NoError(t, err)

	// should find nothing by default...
	res, err := GrepSearch(t.Context(), gitRepo, "\\bmatch\\b", GrepOptions{})
	require.NoError(t, err)
	assert.Empty(t, res)

	// ... unless configured explicitly
	res, err = GrepSearch(t.Context(), gitRepo, "\\bmatch\\b", GrepOptions{Mode: RegExpGrepMode})
	require.NoError(t, err)
	assert.Len(t, res, 1)
	assert.Equal(t, "matching", res[0].Filename)

	// extended expressions, never Perl ones
	res, err = GrepSearch(t.Context(), gitRepo, "ma(t|x)ch!", GrepOptions{Mode: RegExpGrepMode})
	require.NoError(t, err)
	assert.Len(t, res, 1)
	res, err = GrepSearch(t.Context(), gitRepo, "a(?=tch)", GrepOptions{Mode: RegExpGrepMode})
	if err == nil {
		assert.Empty(t, res)
	}
}

func TestGrepRefCommit(t *testing.T) {
	repo, err := openRepositoryWithDefaultContext(filepath.Join(testReposDir, "language_stats_repo"))
	require.NoError(t, err)
	defer repo.Close()

	head, err := repo.GetBranchCommit("master")
	require.NoError(t, err)
	for _, ref := range []string{"master", head.ID.String(), head.ID.String()[:10]} {
		c, err := GrepRefCommit(repo, ref)
		require.NoError(t, err, ref)
		assert.Equal(t, head.ID, c.ID)
	}
	for _, ref := range []string{"", "missing", "-P", "--open-files-in-pager=x", "master~1", "master:README", "master\nHEAD", "HEAD@{1}", "0000000000"} {
		_, err := GrepRefCommit(repo, ref)
		assert.True(t, IsErrNotExist(err), "%q: %v", ref, err)
	}
}
