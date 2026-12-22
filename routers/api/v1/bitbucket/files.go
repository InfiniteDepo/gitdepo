// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"bufio"
	"bytes"
	gocontext "context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"forgejo.org/modules/git"
	"forgejo.org/routers/common"
	"forgejo.org/services/context"
)

const exNoSuchPath = "com.atlassian.bitbucket.content.NoSuchPathException"

// Bitbucket's own page caps for file contents and directory listings.
const (
	maxSourceLines  = 5000
	maxChildren     = 1000
	defaultChildren = 500
	maxLineBytes    = 64 << 10
	maxPageBytes    = 5 << 20 // the text of one page of lines
	maxPathLen      = 4096
)

// Path is Bitbucket's RestPath.
type Path struct {
	Components []string `json:"components"`
	Parent     string   `json:"parent"`
	Name       string   `json:"name"`
	Extension  string   `json:"extension,omitempty"`
	ToString   string   `json:"toString"`
}

func toPath(p string) *Path {
	out := &Path{Components: []string{}, ToString: p}
	if p == "" {
		return out
	}
	out.Components = strings.Split(p, "/")
	out.Name = out.Components[len(out.Components)-1]
	out.Parent = strings.Join(out.Components[:len(out.Components)-1], "/")
	if i := strings.LastIndexByte(out.Name, '.'); i > 0 {
		out.Extension = out.Name[i+1:]
	}
	return out
}

func entryType(e *git.TreeEntry) string {
	switch {
	case e.IsDir():
		return "DIRECTORY"
	case e.IsSubmodule():
		return "SUBMODULE"
	}
	return "FILE"
}

// treePathParam is the path of the request, cleaned: `doc/../x/` is `x`, and nothing leaves the tree.
func treePathParam(ctx *context.APIContext) string {
	return strings.TrimPrefix(path.Clean("/"+ctx.Params("*")), "/")
}

// pathAt resolves the commit `at` names (the default branch by default) and the tree entry of the path; root is true
// for the repository's root directory (entry nil). ok false is answered.
func pathAt(ctx *context.APIContext, treePath string) (commit *git.Commit, entry *git.TreeEntry, rev string, ok bool) {
	rev = ctx.FormString("at")
	if rev == "" {
		rev = ctx.Repo().Repository.DefaultBranch
	}
	if commit, ok = getCommit(ctx, rev); !ok {
		return nil, nil, "", false
	}
	if treePath == "" {
		return commit, nil, rev, true
	}
	var err error = git.ErrNotExist{}
	if len(treePath) <= maxPathLen && !hasControl(treePath) {
		entry, err = commit.GetTreeEntryByPath(treePath)
	}
	if git.IsErrNotExist(err) {
		writeNotFound(ctx, exNoSuchPath, fmt.Sprintf("The path \"%s\" does not exist at revision \"%s\"", treePath, rev))
		return nil, nil, "", false
	} else if err != nil {
		serverError(ctx, "GetTreeEntryByPath", err)
		return nil, nil, "", false
	}
	return commit, entry, rev, true
}

// child is one entry of a directory listing.
type child struct {
	Path      *Path  `json:"path"`
	ContentID string `json:"contentId"`
	Type      string `json:"type"`
	Size      *int64 `json:"size,omitempty"`
}

// line is one line of a file.
type line struct {
	Text string `json:"text"`
}

// fileLines is a page of a file's lines.
type fileLines struct {
	Lines         []line `json:"lines"`
	Start         int    `json:"start"`
	Size          int    `json:"size"`
	Limit         int    `json:"limit"`
	IsLastPage    bool   `json:"isLastPage"`
	NextPageStart *int   `json:"nextPageStart,omitempty"`
	Binary        bool   `json:"binary,omitempty"`
}

// Browse answers a directory listing or a page of a file's lines; `type=true` answers only the type and `size=true`
// only the size.
func Browse(ctx *context.APIContext) {
	treePath := treePathParam(ctx)
	commit, entry, rev, ok := pathAt(ctx, treePath)
	if !ok {
		return
	}
	switch {
	case ctx.FormBool("type"):
		typ := "DIRECTORY"
		if entry != nil {
			typ = entryType(entry)
		}
		ctx.JSON(http.StatusOK, map[string]string{"type": typ})
		return
	case ctx.FormBool("size"):
		var size int64
		if entry != nil && !entry.IsDir() && !entry.IsSubmodule() {
			size = entry.Size()
		}
		ctx.JSON(http.StatusOK, map[string]int64{"size": size})
		return
	}
	if entry == nil || entry.IsDir() {
		browseDirectory(ctx, commit, treePath, rev)
		return
	}
	start, limit := pageParamsWith(ctx, maxSourceLines, maxSourceLines)
	page := fileLines{Lines: []line{}, Start: start, Limit: limit, IsLastPage: true}
	if entry.IsSubmodule() {
		ctx.JSON(http.StatusOK, page)
		return
	}
	blob := entry.Blob()
	sniffed, err := blob.GuessContentType()
	if err != nil {
		serverError(ctx, "GuessContentType", err)
		return
	}
	if !sniffed.IsText() {
		page.Binary = true
		ctx.JSON(http.StatusOK, page)
		return
	}
	rc, err := blob.DataAsync()
	if err != nil {
		serverError(ctx, "DataAsync", err)
		return
	}
	defer rc.Close()
	lines, more, err := readLines(rc, start, limit, maxPageBytes)
	if err != nil {
		serverError(ctx, "readLines", err)
		return
	}
	if more {
		page.IsLastPage = false
		next := start + len(lines)
		page.NextPageStart = &next
	}
	page.Lines = append(page.Lines, lines...)
	page.Size = len(page.Lines)
	ctx.JSON(http.StatusOK, page)
}

// readLines reads up to n lines after skipping start, each without its line ending and cut at maxLineBytes, and
// fewer once they hold budget bytes (at least one line); more tells whether lines follow.
func readLines(r io.Reader, start, n, budget int) (out []line, more bool, err error) {
	br := bufio.NewReaderSize(r, 32<<10)
	var cur []byte
	size := 0
	for i := 0; ; {
		chunk, err := br.ReadSlice('\n')
		if i >= start && len(cur) < maxLineBytes {
			cur = append(cur, chunk[:min(len(chunk), maxLineBytes-len(cur))]...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		if len(chunk) > 0 || len(cur) > 0 {
			if i >= start {
				text := string(bytes.TrimRight(cur, "\r\n"))
				if len(out) == n || len(out) > 0 && size+len(text) > budget {
					return out, true, nil
				}
				out = append(out, line{Text: text})
				size += len(text)
			}
			cur = cur[:0]
			i++
		}
		if err != nil {
			return out, false, nil
		}
	}
}

func browseDirectory(ctx *context.APIContext, commit *git.Commit, treePath, rev string) {
	tree := &commit.Tree
	if treePath != "" {
		var err error
		if tree, err = commit.SubTree(treePath); err != nil {
			serverError(ctx, "SubTree", err)
			return
		}
	}
	entries, err := tree.ListEntries()
	if err != nil {
		serverError(ctx, "ListEntries", err)
		return
	}
	entries.Sort() // directories first, as Bitbucket lists them
	start, limit := pageParamsWith(ctx, defaultChildren, maxChildren)
	children := []*child{}
	for _, e := range entries[min(start, len(entries)):min(start+limit+1, len(entries))] {
		c := &child{Path: toPath(e.Name()), ContentID: e.ID.String(), Type: entryType(e)}
		if c.Type == "FILE" {
			size := e.Size()
			c.Size = &size
		}
		children = append(children, c)
	}
	ctx.JSON(http.StatusOK, map[string]any{
		"path":     toPath(treePath),
		"revision": rev,
		"children": newPage(children, start, limit),
	})
}

// ListFiles lists the paths of the files under a directory (the root by default), relative to it.
func ListFiles(ctx *context.APIContext) {
	treePath := treePathParam(ctx)
	commit, entry, rev, ok := pathAt(ctx, treePath)
	if !ok {
		return
	}
	if entry != nil && !entry.IsDir() {
		writeNotFound(ctx, exNoSuchPath, fmt.Sprintf("The path \"%s\" is not a directory at revision \"%s\"", treePath, rev))
		return
	}
	start, limit := pageParams(ctx)
	out := streamGit(ctx, ctx.Repo().GitRepo.Path, func(c gocontext.Context) *git.Command {
		return git.NewCommand(c, "ls-tree", "-r", "-z", "--name-only").AddDynamicArguments(commit.ID.String() + ":" + treePath)
	})
	defer out.Close()
	br := bufio.NewReader(out)
	files := []string{}
	for i := 0; len(files) <= limit; i++ {
		name, err := br.ReadString(0)
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			serverError(ctx, "ls-tree", err)
			return
		}
		if i >= start {
			files = append(files, strings.TrimSuffix(name, "\x00"))
		}
	}
	ctx.JSON(http.StatusOK, newPage(files, start, limit))
}

// Raw answers a file's content, as the native raw endpoint does.
func Raw(ctx *context.APIContext) {
	treePath := treePathParam(ctx)
	commit, entry, rev, ok := pathAt(ctx, treePath)
	if !ok {
		return
	}
	if entry == nil || entry.IsDir() || entry.IsSubmodule() {
		writeNotFound(ctx, exNoSuchPath, fmt.Sprintf("The path \"%s\" is not a file at revision \"%s\"", treePath, rev))
		return
	}
	defer common.RecordDownload(ctx.Base, ctx.Repo().Repository, "raw", treePath)
	if err := common.ServeBlob(ctx.Base, treePath, entry.Blob(), &commit.Committer.When); err != nil {
		serverError(ctx, "ServeBlob", err)
	}
}
