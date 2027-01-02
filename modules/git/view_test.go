// Copyright 2017 The Gitea Authors. All rights reserved.
// Copyright 2014 The Gogs Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bufio"
	"bytes"
	"encoding/gob"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_localizedExtensions(t *testing.T) {
	tests := []struct {
		name              string
		ext               string
		languageCode      string
		wantLocalizedExts []string
	}{
		{
			name:              "empty language",
			ext:               ".md",
			wantLocalizedExts: []string{".md"},
		},
		{
			name:              "No region - lowercase",
			languageCode:      "en",
			ext:               ".csv",
			wantLocalizedExts: []string{".en.csv", ".csv"},
		},
		{
			name:              "No region - uppercase",
			languageCode:      "FR",
			ext:               ".txt",
			wantLocalizedExts: []string{".fr.txt", ".txt"},
		},
		{
			name:              "With region - lowercase",
			languageCode:      "en-us",
			ext:               ".md",
			wantLocalizedExts: []string{".en-us.md", ".en_us.md", ".en.md", "_en.md", ".md"},
		},
		{
			name:              "With region - uppercase",
			languageCode:      "en-CA",
			ext:               ".MD",
			wantLocalizedExts: []string{".en-ca.MD", ".en_ca.MD", ".en.MD", "_en.MD", ".MD"},
		},
		{
			name:              "With region - all uppercase",
			languageCode:      "ZH-TW",
			ext:               ".md",
			wantLocalizedExts: []string{".zh-tw.md", ".zh_tw.md", ".zh.md", "_zh.md", ".md"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if gotLocalizedExts := localizedExtensions(tt.ext, tt.languageCode); !reflect.DeepEqual(gotLocalizedExts, tt.wantLocalizedExts) {
				t.Errorf("localizedExtensions() = %v, want %v", gotLocalizedExts, tt.wantLocalizedExts)
			}
		})
	}
}

func newViewRepo(t *testing.T) (repo *Repository, head string) {
	work := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a",
			"GIT_COMMITTER_EMAIL=a@example.com", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(work, name), []byte(content), 0o644))
	}
	run("init", "-b", "main")
	write("file10.txt", "ten\n")
	write("file9.txt", "nine\n")
	write("CITATION.cff", "cff\n")
	write("--output=x", "an option\n")
	write("only/one/folder/deep.txt", "deep\n")
	write("docs/README.md", "docs readme\n")
	write("docs/README.pt-br.md", "leiame\n")
	write("sub/README.txt", "txt\n")
	write("sub/README", "plain\n")
	write("sub/.gitattributes", "gen.txt linguist-generated linguist-vendored gitlab-language=go?a=b lockable\n")
	write("sub/gen.txt", "generated\n")
	write("sub/run.sh", "#!/bin/sh\n")
	require.NoError(t, os.Chmod(filepath.Join(work, "sub/run.sh"), 0o755))
	write("latin/caf\xe9.txt", "not UTF-8\n") // Latin-1 names
	write("latin/d\xe9p/only/x.txt", "x\n")
	write("latin/README.\xe9.md", "readme\n")
	require.NoError(t, os.Mkdir(filepath.Join(work, "linked"), 0o755))
	require.NoError(t, os.Symlink("docs", filepath.Join(work, "to-dir")))
	require.NoError(t, os.Symlink("file9.txt", filepath.Join(work, "to-file")))
	require.NoError(t, os.Symlink("../file9.txt", filepath.Join(work, "linked", "README.md")))
	require.NoError(t, os.Symlink("../none", filepath.Join(work, "linked", "readme.org")))
	run("add", ".")
	run("commit", "-m", "first")
	first := run("rev-parse", "HEAD")
	write(".gitmodules", "[submodule \"module\"]\n\tpath = module\n\turl = https://example.com/org/module.git\n")
	run("add", ".")
	run("update-index", "--add", "--cacheinfo", "160000,"+first+",module")
	write("file9.txt", "nine again\n")
	run("add", "file9.txt")
	run("commit", "-m", "second\n\nwith a body")
	head = run("rev-parse", "HEAD")
	dir := filepath.Join(t.TempDir(), "view.git")
	run("clone", "--bare", work, dir)
	repo, err := OpenRepository(t.Context(), dir)
	require.NoError(t, err)
	t.Cleanup(func() { repo.Close() })
	return repo, head
}

func TestView(t *testing.T) {
	repo, head := newViewRepo(t)
	read := func(t *testing.T, treePath, lang string) (*View, string) {
		var out bytes.Buffer
		require.NoError(t, repo.WriteView(t.Context(), head, treePath, lang, true, false, false, &out))
		r := bufio.NewReader(&out)
		view, encoded, err := ReadView(repo, r)
		require.NoError(t, err)
		content, err := io.ReadAll(r)
		require.NoError(t, err)
		again, err := DecodeView(repo, encoded)
		require.NoError(t, err)
		assert.Equal(t, view.Entries, again.Entries)

		// the same view without the trip through its text
		direct, err := repo.GetView(t.Context(), head, treePath, true, false, false)
		require.NoError(t, err)
		assert.Equal(t, direct.Entries, view.Entries)
		assert.Equal(t, direct.Readmes, view.Readmes)
		assert.Equal(t, direct.Latest, view.Latest)
		for id, commit := range direct.commits {
			if id == direct.Latest {
				assert.Equal(t, commit.CommitMessage, view.Commit(id).CommitMessage)
			}
			assert.Equal(t, commit.Summary(), view.Commit(id).Summary())
			assert.Equal(t, commit.Committer.String(), view.Commit(id).Committer.String())
			assert.Equal(t, commit.Committer.When.Unix(), view.Commit(id).Committer.When.Unix())
		}
		return view, string(content)
	}

	t.Run("root", func(t *testing.T) {
		view, content := read(t, "", "pt-BR")
		assert.Equal(t, ViewTree, view.Kind)
		assert.True(t, view.Complete)
		assert.Equal(t, head, view.Latest)
		assert.Equal(t, "second\n\nwith a body\n", view.Commit(view.Latest).CommitMessage)

		// the root comes with the number of commits, for the home page of a reader without the repository; no other
		// view counts them
		commit, err := repo.GetCommit(head)
		require.NoError(t, err)
		count, err := commit.CommitsCount()
		require.NoError(t, err)
		assert.Equal(t, count, view.Commits)
		assert.Positive(t, count)
		for _, other := range []struct {
			path            string
			detailed, light bool
		}{{"docs", false, false}, {"", true, false}, {"", false, true}} {
			var out bytes.Buffer
			require.NoError(t, repo.WriteView(t.Context(), head, other.path, "", false, other.detailed, other.light, &out))
			view, _, err := ReadView(repo, bufio.NewReader(&out))
			require.NoError(t, err)
			assert.Zero(t, view.Commits, other)
		}

		var names, icons []string
		entries := map[string]*ViewEntry{}
		for _, e := range view.Entries {
			names = append(names, e.Name)
			icons = append(icons, e.Icon())
			entries[e.Name] = e
			require.NotNil(t, view.Commit(e.Commit), e.Name)
		}
		assert.Equal(t, []string{"docs", "latin", "linked", "module", "only", "sub", "--output=x", ".gitmodules", "CITATION.cff", "file9.txt", "file10.txt", "to-dir", "to-file"}, names)
		assert.Equal(t, []string{
			"file-directory-fill", "file-directory-fill", "file-directory-fill", "file-submodule", "file-directory-fill", "file-directory-fill", "file", "file", "cross-reference", "file", "file",
			"file-directory-symlink", "file-symlink-file",
		}, icons)
		assert.Equal(t, "only/one/folder", entries["only"].Jump)
		assert.Equal(t, "docs", entries["docs"].Jump)
		assert.Equal(t, "https://example.com/org/module.git", entries["module"].URL)
		assert.Equal(t, "https://example.com/org/module", entries["module"].RefURL("https://gitdepo.example/org/repo"))
		assert.Equal(t, "first\n", view.Commit(entries["file10.txt"].Commit).CommitMessage)
		assert.Equal(t, head, entries["file9.txt"].Commit)

		// no README in the root: the one of docs/, in the reader's language
		readme := view.Readme("pt-BR")
		assert.Equal(t, &ViewReadme{Dir: "docs", Name: "README.pt-br.md", Target: "README.pt-br.md", ID: readme.ID, Size: 7}, readme)
		assert.Equal(t, "leiame\n", content)
		_, content = read(t, "", "")
		assert.Equal(t, "README.md", view.Readme("").Name, "the same view serves readers of every language")
		assert.Equal(t, "docs readme\n", content)
	})

	t.Run("folders", func(t *testing.T) {
		view, content := read(t, "sub", "en-US")
		assert.Equal(t, "README.txt", view.Readme("en-US").Name, "before the one without an extension")
		assert.Empty(t, view.Readme("en-US").Dir)
		assert.Equal(t, "txt\n", content)
		assert.Equal(t, "first\n", view.Commit(view.Latest).CommitMessage)

		view, content = read(t, "linked", "")
		assert.Equal(t, []*ViewReadme{
			{Name: "README.md", Link: true, Target: "file9.txt", ID: view.Readmes[0].ID, Size: 11},
			{Name: "readme.org", Link: true, Broken: true},
		}, view.Readmes)
		assert.Equal(t, view.Readmes[0], view.Readme(""))
		assert.Equal(t, "nine again\n", content)

		view, content = read(t, "only/one", "")
		assert.Nil(t, view.Readme(""))
		assert.Empty(t, content)
		require.Len(t, view.Entries, 1)
		assert.Equal(t, "folder", view.Entries[0].Jump)
	})

	t.Run("names that aren't UTF-8", func(t *testing.T) {
		view, content := read(t, "latin", "")
		require.Len(t, view.Entries, 3)
		assert.Equal(t, "d\xe9p", view.Entries[0].Name)
		assert.Equal(t, "d\xe9p/only", view.Entries[0].Jump)
		assert.Equal(t, "caf\xe9.txt", view.Entries[1].Name)
		assert.Equal(t, "README.\xe9.md", view.Readme("\xe9").Name)
		assert.Equal(t, "readme\n", content)
		_, err := repo.GetView(t.Context(), head, "latin/"+view.Entries[1].Name, true, false, false)
		require.NoError(t, err)
	})

	t.Run("not a folder", func(t *testing.T) {
		view, content := read(t, "--output=x", "")
		assert.Equal(t, ViewFile, view.Kind)
		assert.True(t, view.Complete)
		assert.Equal(t, &ViewFileInfo{Mode: EntryModeBlob, ID: view.File.ID, Size: 10}, view.File)
		assert.Equal(t, "an option\n", content)
		assert.Equal(t, "first\n", view.Commit(view.Latest).CommitMessage)
		assert.Equal(t, view.File.ID, view.ContentID("en-US"))

		view, content = read(t, "file9.txt", "")
		assert.Equal(t, "nine again\n", content)
		assert.Equal(t, head, view.Latest)
		assert.Equal(t, "second\n\nwith a body\n", view.Commit(view.Latest).CommitMessage, "the last commit of a file is whole")

		view, content = read(t, "sub/gen.txt", "")
		assert.Equal(t, &ViewFileInfo{Mode: EntryModeBlob, ID: view.File.ID, Size: 10, Vendored: true, Generated: true, Language: "go"}, view.File)
		assert.Equal(t, "generated\n", content)
		view, _ = read(t, "sub/run.sh", "")
		assert.True(t, view.File.IsExecutable())

		// symbolic links: the content is where they point, the target the path of what they lead to
		view, content = read(t, "linked/README.md", "")
		assert.True(t, view.File.IsLink())
		assert.Equal(t, "file9.txt", view.File.Target)
		assert.Equal(t, "../file9.txt", content)
		view, _ = read(t, "to-dir", "")
		assert.Equal(t, "docs", view.File.Target)
		view, content = read(t, "linked/readme.org", "")
		assert.Empty(t, view.File.Target, "a link that leads nowhere")
		assert.Equal(t, "../none", content)
		view, content = read(t, "latin/caf\xe9.txt", "")
		assert.Equal(t, "not UTF-8\n", content)
		assert.NotNil(t, view.File)
		view, _ = read(t, "module", "")
		assert.Equal(t, ViewSubmodule, view.Kind)
		assert.Equal(t, "https://example.com/org/module.git", view.URL)

		for _, missing := range []string{"none", "file9.txt/x", "docs/none"} {
			_, err := repo.GetView(t.Context(), head, missing, true, false, false)
			assert.True(t, IsErrNotExist(err), "%s: %v", missing, err)
		}
		_, err := repo.GetView(t.Context(), strings.Repeat("f", 40), "", true, false, false)
		assert.True(t, IsErrNotExist(err), "%v", err)
	})
}

func TestDecodeViewOfOlderVersion(t *testing.T) {
	var encoded bytes.Buffer
	require.NoError(t, gob.NewEncoder(&encoded).Encode(&View{Kind: ViewFile}))
	_, err := DecodeView(nil, encoded.Bytes())
	require.Error(t, err, "a file's view without the file can't be used")
}

func TestDetailedView(t *testing.T) {
	repo, head := newViewRepo(t)
	first, err := repo.GetCommit(head + "~1")
	require.NoError(t, err)
	read := func(t *testing.T, treePath string) (*View, string) {
		var out bytes.Buffer
		require.NoError(t, repo.WriteView(t.Context(), head, treePath, "en-US", false, true, false, &out))
		r := bufio.NewReader(&out)
		view, _, err := ReadView(repo, r)
		require.NoError(t, err)
		content, err := io.ReadAll(r)
		require.NoError(t, err)
		return view, string(content)
	}
	entry := func(view *View, name string) *ViewEntry {
		for _, e := range view.Entries {
			if e.Name == name {
				return e
			}
		}
		require.Fail(t, "no entry "+name)
		return nil
	}

	view, content := read(t, "")
	assert.Empty(t, content, "no README follows a detailed view")
	assert.Empty(t, view.Readmes)
	assert.True(t, view.Complete)
	assert.Equal(t, &ViewEntry{Mode: EntryModeTree, ID: view.Self.ID, Commit: head}, view.Self)
	nine := entry(view, "file9.txt")
	assert.Equal(t, int64(11), nine.Size)
	assert.Equal(t, head, nine.Commit)
	assert.Equal(t, int64(1767225600), view.Commit(nine.Commit).Committer.When.Unix())
	assert.Equal(t, "file9.txt", entry(view, "to-file").Target)
	assert.Equal(t, int64(9), entry(view, "to-file").Size)
	assert.Equal(t, first.ID.String(), entry(view, "docs").Commit)
	assert.Zero(t, entry(view, "docs").Size)
	assert.Equal(t, "https://example.com/org/module.git", entry(view, "module").URL)

	view, content = read(t, "file9.txt")
	assert.Equal(t, "nine again\n", content)
	assert.Equal(t, &ViewEntry{Name: "file9.txt", Mode: EntryModeBlob, ID: view.File.ID, Size: 11, Commit: head}, view.Self)

	view, content = read(t, "linked/readme.org")
	assert.Equal(t, "../none", content)
	assert.Equal(t, "../none", view.Self.Target, "as the link has it, also when it leads nowhere")
	assert.Equal(t, first.ID.String(), view.Self.Commit)

	view, content = read(t, "module")
	assert.Empty(t, content)
	assert.Equal(t, ViewSubmodule, view.Kind)
	assert.Equal(t, &ViewEntry{Name: "module", Mode: EntryModeCommit, ID: first.ID.String(), Commit: head, URL: "https://example.com/org/module.git", Size: view.Self.Size}, view.Self)
	assert.NotNil(t, view.Commit(head))

	view, _ = read(t, "only/one")
	assert.Equal(t, "one", view.Self.Name)
	assert.Equal(t, first.ID.String(), view.Self.Commit)
}

func TestTreeListAndSizedBlob(t *testing.T) {
	repo, head := newViewRepo(t)
	read := func(id string, recursive bool, skip, limit int) *TreeList {
		var out bytes.Buffer
		require.NoError(t, repo.WriteTreeList(id, "", recursive, false, false, skip, limit, &out))
		list, err := ReadTreeList(&out)
		require.NoError(t, err)
		return list
	}
	all := read(head, false, 0, 100)
	assert.Equal(t, len(all.Entries), all.Total)
	tree, err := repo.GetTree(head)
	require.NoError(t, err)
	entries, err := tree.ListEntries()
	require.NoError(t, err)
	require.Len(t, all.Entries, len(entries))
	for i, e := range entries {
		assert.Equal(t, TreeListEntry{Path: e.Name(), Mode: e.Mode(), ID: e.ID.String(), Size: e.Size()}, all.Entries[i])
	}
	assert.Equal(t, all.ID, read(all.ID, false, 0, 1).ID, "by the ID of the tree")

	page := read(head, false, 2, 3)
	assert.Equal(t, all.Total, page.Total)
	assert.Equal(t, all.Entries[2:5], page.Entries)
	assert.Empty(t, read(head, false, all.Total, 3).Entries)
	assert.Empty(t, read(head, false, math.MaxInt, math.MaxInt).Entries, "a page past the end")
	assert.Equal(t, all.Entries[1:], read(head, false, 1, math.MaxInt).Entries)
	assert.Equal(t, all.Entries, read(head, false, -1, math.MaxInt).Entries)

	deep := read(head, true, 0, 1000)
	assert.Greater(t, deep.Total, all.Total)
	var paths []string
	for _, e := range deep.Entries {
		paths = append(paths, e.Path)
	}
	assert.Contains(t, paths, "only/one/folder/deep.txt")
	assert.Contains(t, paths, "latin/caf\xe9.txt")

	_, err = repo.GetTreeList(strings.Repeat("f", 40), "", false, false, false, 0, 1)
	assert.True(t, IsErrNotExist(err), "%v", err)

	// a path in the commit: a folder's entries, or what the path is and the content of a file
	open := func(treePath string, recursive, filesOnly bool, skip, limit int) (*TreeList, string) {
		var out bytes.Buffer
		require.NoError(t, repo.WriteTreeList(head, treePath, recursive, filesOnly, false, skip, limit, &out))
		r := bufio.NewReader(&out)
		list, err := ReadTreeList(r)
		require.NoError(t, err)
		content, err := io.ReadAll(r)
		require.NoError(t, err)
		return list, string(content)
	}
	names := func(list *TreeList) (paths []string) {
		for _, e := range list.Entries {
			paths = append(paths, e.Path)
		}
		return paths
	}
	sub, content := open("sub", false, false, 0, 100)
	assert.Empty(t, content)
	assert.Nil(t, sub.Entry)
	assert.Equal(t, []string{".gitattributes", "README", "README.txt", "gen.txt", "run.sh"}, names(sub))
	subTree, err := tree.SubTree("sub")
	require.NoError(t, err)
	assert.Equal(t, subTree.ID.String(), sub.ID)
	only, _ := open("only", true, false, 0, 100)
	assert.Equal(t, []string{"one", "one/folder", "one/folder/deep.txt"}, names(only))
	only, _ = open("only", false, true, 0, 100)
	assert.Equal(t, []string{"one/folder/deep.txt"}, names(only))
	files, _ := open("", false, true, 0, 1000)
	assert.Contains(t, names(files), "module", "a submodule is no folder")
	assert.NotContains(t, names(files), "sub")
	page, _ = open("", false, true, 2, 3)
	assert.Equal(t, files.Entries[2:5], page.Entries)

	// folders and the submodule first, as Entries.Sort has them, and pages of that order
	sorted := slices.Clone(entries)
	sorted.Sort()
	var want []TreeListEntry
	for _, e := range sorted {
		want = append(want, TreeListEntry{Path: e.Name(), Mode: e.Mode(), ID: e.ID.String(), Size: e.Size()})
	}
	require.Equal(t, EntryModeCommit, want[3].Mode, "%+v", want)
	require.Equal(t, EntryModeBlob, want[6].Mode)
	for _, page := range [][2]int{{0, 100}, {0, 3}, {3, 4}, {len(want) - 1, 5}, {len(want), 5}, {math.MaxInt, math.MaxInt}} {
		got, err := repo.GetTreeList(head, "", false, false, true, page[0], page[1])
		require.NoError(t, err)
		start := min(page[0], len(want))
		assert.Equal(t, want[start:start+min(page[1], len(want)-start)], append([]TreeListEntry{}, got.Entries...), "%v", page)
		assert.Equal(t, len(want), got.Total)
	}
	inGitOrder, err := tree.ListEntries()
	require.NoError(t, err)
	assert.Equal(t, entries, inGitOrder, "the tree's own list keeps its order")

	file, content := open("file9.txt", false, false, 0, 1)
	assert.Equal(t, "nine again\n", content)
	assert.Equal(t, &TreeList{Entry: &TreeListEntry{Path: "file9.txt", Mode: EntryModeBlob, ID: file.Entry.ID, Size: 11}}, file)
	link, content := open("to-file", false, true, 5, 1)
	assert.Equal(t, "file9.txt", content)
	assert.Equal(t, EntryModeSymlink, link.Entry.Mode)
	module, content := open("module", false, false, 0, 1)
	assert.Empty(t, content)
	assert.Equal(t, EntryModeCommit, module.Entry.Mode)
	_, err = repo.GetTreeList(head, "none", false, false, false, 0, 1)
	assert.True(t, IsErrNotExist(err), "%v", err)
	_, err = repo.GetTreeList(head, "file9.txt/x", false, false, false, 0, 1)
	assert.True(t, IsErrNotExist(err), "%v", err)

	blob, err := tree.GetBlobByPath("file9.txt")
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, repo.WriteSizedBlob(blob.ID.String(), &out))
	assert.Equal(t, blob.ID.String()+" 11\nnine again\n", out.String())
	err = repo.WriteSizedBlob(strings.Repeat("f", 40), &out)
	assert.True(t, IsErrNotExist(err), "%v", err)
}

func TestPaths(t *testing.T) {
	repo, head := newViewRepo(t)
	find := func(q PathQuery, skip int) (found []*PathFound) {
		var out bytes.Buffer
		require.NoError(t, repo.WritePaths(head, q, skip, &out))
		for f, err := range ReadPaths(bufio.NewReader(&out)) {
			require.NoError(t, err)
			found = append(found, f)
		}
		return found
	}
	paths := func(found []*PathFound) (paths []string) {
		for _, f := range found {
			paths = append(paths, fmt.Sprintf("%d:%s", f.Group, f.Path))
		}
		return paths
	}

	// of each group the first path the commit has, with its content; a group the commit has nothing of is left out
	found := find(PathQuery{Groups: [][]string{{"none", "sub/README", "file9.txt"}, {"nothing"}, {"docs"}, {"module"}, {"to-file"}, {"--output=x"}}}, 0)
	require.Equal(t, []string{"0:sub/README", "2:docs", "3:module", "4:to-file", "5:--output=x"}, paths(found))
	assert.Equal(t, "plain\n", string(found[0].Content))
	assert.True(t, found[0].IsFile())
	assert.EqualValues(t, 6, found[0].Size)
	assert.False(t, found[1].IsFile(), "a folder")
	assert.False(t, found[1].HasContent)
	assert.False(t, found[2].IsFile(), "a submodule")
	assert.Equal(t, EntryModeSymlink, found[3].Mode)
	assert.Equal(t, "file9.txt", string(found[3].Content), "a symbolic link has its target as content")
	blob, err := repo.GetBlob(found[4].ID)
	require.NoError(t, err)
	assert.Equal(t, blob.Size(), found[4].Size)

	// names in another case are found only when asked to, and come as the commit has them
	assert.Empty(t, find(PathQuery{Groups: [][]string{{"SUB/readme", "sub/readme.TXT"}}}, 0))
	found = find(PathQuery{Groups: [][]string{{"SUB/readme", "sub/readme.TXT"}, {"citation.CFF"}, {"FILE9.txt", "file10.txt"}}, Fold: 2}, 0)
	assert.Equal(t, []string{"0:sub/README.txt", "1:CITATION.cff", "2:file10.txt"}, paths(found), "only the last name, as GetTreeEntryByFoldedPath, and only in the first groups")

	// after a folder come its entries with one of the extensions, not those of its folders
	found = find(PathQuery{Groups: [][]string{{"docs"}, {"sub"}, {"only"}}, Exts: []string{".md", ".txt"}}, 0)
	require.Equal(t, []string{"0:docs", "0:docs/README.md", "0:docs/README.pt-br.md", "1:sub", "1:sub/README.txt", "1:sub/gen.txt", "2:only"}, paths(found))
	assert.True(t, found[1].InFolder)
	assert.False(t, found[0].InFolder)
	assert.Equal(t, "docs readme\n", string(found[1].Content))
	assert.Equal(t, "generated\n", string(found[5].Content))

	// the rest after the first paths found is the same
	all := find(PathQuery{Groups: [][]string{{"docs"}, {"sub"}, {"file9.txt"}}, Exts: []string{".md", ".txt"}, Limit: 12}, 0)
	for skip := range len(all) + 2 {
		assert.Equal(t, all[min(skip, len(all)):], append([]*PathFound{}, find(PathQuery{Groups: [][]string{{"docs"}, {"sub"}, {"file9.txt"}}, Exts: []string{".md", ".txt"}, Limit: 12}, skip)...), "skip %d", skip)
	}

	// a file above the limit comes without its content, and so does every file once the ones before hold as much
	found = find(PathQuery{Groups: [][]string{{"docs"}, {"file9.txt"}, {"file10.txt"}}, Exts: []string{".md"}, Limit: 11}, 0)
	require.Equal(t, []string{"0:docs", "0:docs/README.md", "0:docs/README.pt-br.md", "1:file9.txt", "2:file10.txt"}, paths(found))
	assert.False(t, found[1].HasContent, "12 bytes")
	assert.True(t, found[2].HasContent, "7 bytes")
	assert.True(t, found[3].HasContent, "11 bytes, 7 before it")
	assert.False(t, found[4].HasContent, "4 bytes, 18 before it")
	assert.EqualValues(t, 4, found[4].Size)
	assert.True(t, found[4].IsFile())

	// no commit, and an output that was cut off
	require.True(t, IsErrNotExist(repo.WritePaths(strings.Repeat("f", 40), PathQuery{Groups: [][]string{{"docs"}}}, 0, io.Discard)))
	var out bytes.Buffer
	require.NoError(t, repo.WritePaths(head, PathQuery{Groups: [][]string{{"file9.txt"}, {"sub/README"}}}, 0, &out))
	for cut := range out.Len() {
		var last error
		n := 0
		for _, err := range ReadPaths(bufio.NewReader(bytes.NewReader(out.Bytes()[:cut]))) {
			last = err
			n++
		}
		require.Error(t, last, "cut at %d of %d", cut, out.Len())
		require.LessOrEqual(t, n, 3)
	}
}

func TestFilePreview(t *testing.T) {
	repo, head := newViewRepo(t)

	// a preview has the language the repository gives the file, and no search of the history for its last change
	info, blob, err := repo.GetFile(head, "sub/gen.txt", true)
	require.NoError(t, err)
	assert.Equal(t, "go", info.Language)
	assert.True(t, info.LastModified.IsZero())
	assert.Equal(t, blob.ID.String(), info.ID)
	assert.Equal(t, blob.Size(), info.Size)

	plain, _, err := repo.GetFile(head, "sub/gen.txt", false)
	require.NoError(t, err)
	assert.Empty(t, plain.Language)
	assert.False(t, plain.LastModified.IsZero())
	assert.Equal(t, info.ID, plain.ID)

	info, _, err = repo.GetFile(head[:12], "--output=x", true) // an abbreviated commit ID, a name like an option
	require.NoError(t, err)
	assert.Empty(t, info.Language)

	for _, path := range []string{"sub", "none.txt"} {
		_, _, err = repo.GetFile(head, path, true)
		assert.True(t, IsErrNotExist(err), path)
	}
	_, _, err = repo.GetFile(strings.Repeat("0", 40), "file9.txt", true)
	assert.True(t, IsErrNotExist(err))

	var out bytes.Buffer
	require.NoError(t, repo.WriteFile(head, "sub/gen.txt", true, &out))
	line, content, _ := strings.Cut(out.String(), "\n")
	assert.Contains(t, line, `"Language":"go"`)
	assert.Len(t, content, int(blob.Size()))
}

func TestLightView(t *testing.T) {
	repo, head := newViewRepo(t)
	full, err := repo.GetView(t.Context(), head, "", true, false, false)
	require.NoError(t, err)

	// the same entries and READMEs, and no commit at all
	var out bytes.Buffer
	require.NoError(t, repo.WriteView(t.Context(), head, "", "en-US", false, false, true, &out))
	r := bufio.NewReader(&out)
	light, _, err := ReadView(repo, r)
	require.NoError(t, err)
	assert.Equal(t, ViewTree, light.Kind)
	assert.False(t, light.Complete)
	assert.Empty(t, light.Latest)
	require.Len(t, light.Entries, len(full.Entries))
	for i, e := range light.Entries {
		assert.Equal(t, full.Entries[i].Name, e.Name)
		assert.Equal(t, full.Entries[i].ID, e.ID)
		assert.Empty(t, e.Commit)
	}
	assert.Equal(t, full.Readmes, light.Readmes)
	require.NotNil(t, light.Readme("en-US"))
	content, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Len(t, content, int(light.Readme("en-US").Size))
}

func TestObjectsAndLockables(t *testing.T) {
	repo, head := newViewRepo(t)
	commit, err := repo.GetCommit(head)
	require.NoError(t, err)
	entry, err := commit.GetTreeEntryByPath("file9.txt")
	require.NoError(t, err)
	blob := entry.ID.String()

	ids := []string{head, head[:7], strings.Repeat("0", 40), "abcdef0", blob, head[:10] + "x"}
	var out bytes.Buffer
	require.NoError(t, repo.WriteObjects(ids, &out))
	exist, err := ReadObjects(&out, len(ids))
	require.NoError(t, err)
	assert.Equal(t, []bool{true, true, false, false, true, false}, exist)

	// one git process answers for every ID: one the repository lacks doesn't end it
	process := repo.check
	require.NotNil(t, process)
	many := []string{head}
	for i := range 2000 {
		many = append(many, fmt.Sprintf("%07d", 1000000+i))
	}
	many = append(many, blob)
	out.Reset()
	require.NoError(t, repo.WriteObjects(many, &out))
	exist, err = ReadObjects(&out, len(many))
	require.NoError(t, err)
	assert.True(t, exist[0])
	assert.True(t, exist[len(many)-1])
	assert.NotContains(t, exist[1:len(many)-1], true)
	assert.Same(t, process, repo.check)
	for _, bad := range []string{"", "1", "10", "12\n", "1x\n", "111\n"[:3]} {
		_, err = ReadObjects(strings.NewReader(bad), 2)
		require.Error(t, err, "%q", bad)
	}

	// a file to link to, and the lockable attribute of the commit's own .gitattributes files
	paths := []string{"file9.txt", "sub/gen.txt", "sub/other.bin", "sub", "none/at/all", "--output=x"}
	out.Reset()
	require.NoError(t, repo.WriteLockables(head, paths, &out))
	linkable, lockable, err := ReadLockables(&out, len(paths))
	require.NoError(t, err)
	assert.Equal(t, []bool{true, true, false, false, false, true}, linkable)
	assert.Equal(t, []bool{false, true, false, false, false, false}, lockable)
	require.ErrorAs(t, repo.WriteLockables(strings.Repeat("0", 40), paths, &out), &ErrNotExist{})
	for _, bad := range []string{"", "3", "34\n", "3"} {
		_, _, err = ReadLockables(strings.NewReader(bad), 1)
		require.Error(t, err, "%q", bad)
	}
}
