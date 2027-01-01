// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"

	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/httpcache"
	"forgejo.org/modules/typesniffer"
	"forgejo.org/routers/common"
	"forgejo.org/services/context"
	files_service "forgejo.org/services/repository/files"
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

func entryType(e *git.TreeListEntry) string {
	switch {
	case e == nil || e.Mode == git.EntryModeTree:
		return "DIRECTORY"
	case e.Mode == git.EntryModeCommit:
		return "SUBMODULE"
	}
	return "FILE"
}

// treePathParam is the path of the request, cleaned: `doc/../x/` is `x`, and nothing leaves the tree.
func treePathParam(ctx *context.APIContext) string {
	return strings.TrimPrefix(path.Clean("/"+ctx.Params("*")), "/")
}

// openPath resolves the commit `at` names (the default branch by default) and reads the path there with one
// operation (files_service.OpenTree): the entries of a folder, or the entry of anything else with the content of a
// file, which the caller closes. ok false is answered.
func openPath(ctx *context.APIContext, treePath string, recursive, filesOnly bool, skip, limit int) (commit *git.Commit, list *git.TreeList, content io.ReadCloser, rev string, ok bool) {
	rev = ctx.FormString("at")
	if rev == "" {
		rev = ctx.Repo().Repository.DefaultBranch
	}
	if commit, ok = getCommit(ctx, rev); !ok {
		return nil, nil, nil, "", false
	}
	var err error = git.ErrNotExist{}
	if len(treePath) <= maxPathLen && !hasControl(treePath) {
		list, content, err = files_service.OpenTree(ctx, ctx.Repo().Repository, ctx.Repo().GitRepo, commit.ID.String(), treePath, recursive, filesOnly, skip, limit)
	}
	if git.IsErrNotExist(err) {
		writeNotFound(ctx, exNoSuchPath, fmt.Sprintf("The path \"%s\" does not exist at revision \"%s\"", treePath, rev))
		return nil, nil, nil, "", false
	} else if err != nil {
		serverError(ctx, "OpenTree", err)
		return nil, nil, nil, "", false
	}
	return commit, list, content, rev, true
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
	limit := gitpod.MaxTreeEntries // the whole folder: it is sorted before a page of it is taken
	if ctx.FormBool("type") || ctx.FormBool("size") {
		limit = 1
	}
	commit, list, content, rev, ok := openPath(ctx, treePath, false, false, 0, limit)
	if !ok {
		return
	}
	if content != nil {
		defer content.Close()
	}
	entry := list.Entry
	switch {
	case ctx.FormBool("type"):
		ctx.JSON(http.StatusOK, map[string]string{"type": entryType(entry)})
		return
	case ctx.FormBool("size"):
		var size int64
		if entryType(entry) == "FILE" {
			size = entry.Size
		}
		ctx.JSON(http.StatusOK, map[string]int64{"size": size})
		return
	}
	if entry == nil {
		browseDirectory(ctx, commit, list, treePath, rev)
		return
	}
	start, limit := pageParamsWith(ctx, maxSourceLines, maxSourceLines)
	page := fileLines{Lines: []line{}, Start: start, Limit: limit, IsLastPage: true}
	if content == nil { // a submodule
		ctx.JSON(http.StatusOK, page)
		return
	}
	br := bufio.NewReaderSize(content, 32<<10)
	head, err := br.Peek(1024) // what the type is guessed from
	if err != nil && !errors.Is(err, io.EOF) {
		serverError(ctx, "Peek", err)
		return
	}
	if !typesniffer.DetectContentType(head, entry.Path).IsText() {
		page.Binary = true
		ctx.JSON(http.StatusOK, page)
		return
	}
	lines, more, err := readLines(br, start, limit, maxPageBytes)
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

func browseDirectory(ctx *context.APIContext, commit *git.Commit, list *git.TreeList, treePath, rev string) {
	entries := list.Entries
	for len(entries) < list.Total { // a folder of more entries than one operation returns
		more, _, err := files_service.OpenTree(ctx, ctx.Repo().Repository, ctx.Repo().GitRepo, commit.ID.String(), treePath, false, false, len(entries), gitpod.MaxTreeEntries)
		if err == nil && len(more.Entries) == 0 {
			err = errors.New("the folder has fewer entries than it said")
		}
		if err != nil {
			serverError(ctx, "OpenTree", err)
			return
		}
		entries = append(entries, more.Entries...)
	}
	slices.SortFunc(entries, func(a, b git.TreeListEntry) int { // directories first, as Bitbucket lists them
		if aDir, bDir := entryType(&a) != "FILE", entryType(&b) != "FILE"; aDir != bDir {
			if aDir {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	start, limit := pageParamsWith(ctx, defaultChildren, maxChildren)
	start = min(start, len(entries))
	children := []*child{}
	for _, e := range entries[start : start+min(limit+1, len(entries)-start)] {
		c := &child{Path: toPath(e.Path), ContentID: e.ID, Type: entryType(&e)}
		if c.Type == "FILE" {
			c.Size = &e.Size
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
	start, limit := pageParams(ctx)
	_, list, content, rev, ok := openPath(ctx, treePath, false, true, start, limit+1)
	if !ok {
		return
	}
	if list.Entry != nil {
		if content != nil {
			content.Close()
		}
		writeNotFound(ctx, exNoSuchPath, fmt.Sprintf("The path \"%s\" is not a directory at revision \"%s\"", treePath, rev))
		return
	}
	files := []string{}
	for _, e := range list.Entries {
		files = append(files, e.Path)
	}
	ctx.JSON(http.StatusOK, newPage(files, start, limit))
}

// Raw answers a file's content, as the native raw endpoint does.
func Raw(ctx *context.APIContext) {
	treePath := treePathParam(ctx)
	commit, list, content, rev, ok := openPath(ctx, treePath, false, false, 0, 1)
	if !ok {
		return
	}
	if content == nil {
		writeNotFound(ctx, exNoSuchPath, fmt.Sprintf("The path \"%s\" is not a file at revision \"%s\"", treePath, rev))
		return
	}
	defer content.Close()
	defer common.RecordDownload(ctx.Base, ctx.Repo().Repository, "raw", treePath)
	if !httpcache.HandleGenericETagTimeCache(ctx.Req, ctx.Resp, `"`+list.Entry.ID+`"`, &commit.Committer.When) {
		common.ServeContentByReader(ctx.Base, treePath, list.Entry.Size, content)
	}
}
