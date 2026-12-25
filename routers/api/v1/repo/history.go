// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	stdctx "context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"forgejo.org/models"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/routers/common"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
	files_service "forgejo.org/services/repository/files"
)

// MaxBlameLines is the most lines one blame request returns.
const MaxBlameLines = 1000

// MaxFollowSkip is the most commits a page of a followed path history may skip: git can't skip them by itself, so
// every page reads all the commits before it.
const MaxFollowSkip = 5000

// historyRepoReady answers 409 for an empty repository, which has no commits to read.
func historyRepoReady(ctx *context.APIContext) bool {
	if ctx.Repo().Repository.IsEmpty {
		ctx.JSON(http.StatusConflict, api.APIError{Message: "Git Repository is empty.", URL: setting.API.SwaggerURL})
		return false
	}
	return true
}

// historyCommit resolves a ref (branch, tag or commit; empty = the default branch) to its commit, or answers 404
// (422 for a ref with control characters, which no ref name has).
func historyCommit(ctx *context.APIContext, gitRepo *git.Repository, ref string) *git.Commit {
	if ref == "" {
		ref = ctx.Repo().Repository.DefaultBranch
	}
	if strings.ContainsFunc(ref, unicode.IsControl) {
		ctx.Error(http.StatusUnprocessableEntity, "", "invalid ref")
		return nil
	}
	commit, err := gitRepo.GetCommit(ref)
	if err != nil {
		if !git.IsErrNotExist(err) || gitRepo.Ctx.Err() != nil {
			historyError(ctx, gitRepo.Ctx, "GetCommit", err)
			return nil
		}
		ctx.NotFound()
		return nil
	}
	return commit
}

// historyError answers 503 with Retry-After when a git command ran out of time, else 500. gitCtx is the context
// the git commands ran under: once it expired, git is killed and the error need not say why.
func historyError(ctx *context.APIContext, gitCtx stdctx.Context, name string, err error) {
	if errors.Is(err, stdctx.DeadlineExceeded) || errors.Is(gitCtx.Err(), stdctx.DeadlineExceeded) {
		ctx.RespHeader().Set("Retry-After", "60")
		ctx.Error(http.StatusServiceUnavailable, "", "the query took too long")
		return
	}
	ctx.ServerError(name, err)
}

// GetBlame blames a range of lines of a file
func GetBlame(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/blame/{filepath} repository repoGetBlame
	// ---
	// summary: Get the blame of a range of lines of a file
	// description: Pages by line range, at most 1000 lines per request. `.git-blame-ignore-revs` is not applied.
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: filepath
	//   in: path
	//   description: path of the file
	//   type: string
	//   required: true
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default the repository’s default branch"
	//   type: string
	// - name: from
	//   in: query
	//   description: first line (1-based, default 1)
	//   type: integer
	// - name: to
	//   in: query
	//   description: last line, inclusive (default and at most from + 999, cut at the end of the file)
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/Blame"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/EmptyRepository"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if !historyRepoReady(ctx) {
		return
	}
	commit := historyCommit(ctx, ctx.Repo().GitRepo, ctx.FormTrim("ref"))
	if commit == nil {
		return
	}
	treePath := files_service.CleanUploadFileName(ctx.Params("*"))
	if treePath == "" {
		ctx.NotFound()
		return
	}
	entry, err := commit.GetTreeEntryByPath(treePath)
	if err != nil {
		ctx.NotFoundOrServerError("GetTreeEntryByPath", git.IsErrNotExist, err)
		return
	}
	if !entry.IsRegular() && !entry.IsExecutable() {
		ctx.Error(http.StatusUnprocessableEntity, "", "not a file")
		return
	}
	if entry.Size() >= setting.UI.MaxDisplayFileSize {
		ctx.Error(http.StatusUnprocessableEntity, "", "the file is too large to blame")
		return
	}
	total, err := countLines(entry.Blob())
	if err != nil {
		ctx.ServerError("countLines", err)
		return
	}

	from, to, ok := blameRange(ctx, total)
	if !ok {
		return
	}
	result := &api.Blame{SHA: commit.ID.String(), Path: treePath, TotalLines: total, From: from, To: to, Ranges: []*api.BlameRange{}, Commits: []*api.BlameCommit{}}
	if total == 0 {
		ctx.JSON(http.StatusOK, result)
		return
	}

	lines, commits, err := git.BlameLines(ctx, ctx.Repo().GitRepo.Path, commit.ID.String(), treePath, from, to)
	if err != nil {
		historyError(ctx, ctx, "BlameLines", err)
		return
	}
	for _, l := range lines {
		if last := len(result.Ranges) - 1; last >= 0 && result.Ranges[last].SHA == l.SHA && result.Ranges[last].To+1 == l.Line {
			result.Ranges[last].To = l.Line
			result.Ranges[last].Lines = append(result.Ranges[last].Lines, l.Content)
			continue
		}
		result.Ranges = append(result.Ranges, &api.BlameRange{From: l.Line, To: l.Line, SHA: l.SHA, Lines: []string{l.Content}})
	}
	for _, c := range commits {
		result.Commits = append(result.Commits, &api.BlameCommit{
			SHA:          c.SHA,
			Author:       blameUser(c.Author, c.AuthorMail, c.AuthorTime, c.AuthorTZ),
			Committer:    blameUser(c.Committer, c.CommitterMail, c.CommitterTime, c.CommitterTZ),
			Summary:      c.Summary,
			Path:         c.Filename,
			PreviousSHA:  c.PreviousSHA,
			PreviousPath: c.PreviousPath,
			Boundary:     c.Boundary,
		})
	}
	ctx.JSON(http.StatusOK, result)
}

// blameRange reads from and to and checks them against the file's length (an empty file has only line 1 to 0).
func blameRange(ctx *context.APIContext, total int) (from, to int, ok bool) {
	from = 1
	if s := ctx.FormString("from"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			ctx.Error(http.StatusUnprocessableEntity, "", "from must be a line number (1 or more)")
			return 0, 0, false
		}
		from = n
	}
	to = from + MaxBlameLines - 1
	if s := ctx.FormString("to"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < from {
			ctx.Error(http.StatusUnprocessableEntity, "", "to must be a line number not before from")
			return 0, 0, false
		}
		to = min(n, to)
	}
	if total == 0 && from == 1 {
		return 1, 0, true
	}
	if from > total {
		ctx.Error(http.StatusUnprocessableEntity, "", fmt.Sprintf("from is past the end of the file (%d lines)", total))
		return 0, 0, false
	}
	return from, min(to, total), true
}

func countLines(blob *git.Blob) (int, error) {
	r, err := blob.DataAsync()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	buf := make([]byte, 32*1024)
	lines, last := 0, byte('\n')
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			if b == '\n' {
				lines++
			}
		}
		if n > 0 {
			last = buf[n-1]
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if last != '\n' {
		lines++ // a last line without a newline
	}
	return lines, nil
}

func blameUser(name, email string, unix int64, tz string) *api.CommitUser {
	when := time.Unix(unix, 0).UTC()
	if t, err := time.Parse("-0700", tz); err == nil {
		when = when.In(t.Location())
	}
	return &api.CommitUser{Identity: api.Identity{Name: name, Email: email}, Date: when.Format(time.RFC3339)}
}

// GetCommitAncestry tells whether one commit is an ancestor of another
func GetCommitAncestry(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/git/is-ancestor repository repoGetCommitAncestry
	// ---
	// summary: Tell whether a commit is an ancestor of another (a commit is its own ancestor)
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: ancestor
	//   in: query
	//   description: the possible ancestor (commit, branch or tag)
	//   type: string
	//   required: true
	// - name: descendant
	//   in: query
	//   description: the possible descendant (commit, branch or tag)
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/CommitAncestry"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/EmptyRepository"
	//   "422":
	//     "$ref": "#/responses/validationError"

	a, b, ok := historyCommitPair(ctx, "ancestor", "descendant")
	if !ok {
		return
	}
	is, err := ctx.Repo().GitRepo.IsAncestor(a, b)
	if err != nil {
		historyError(ctx, ctx, "IsAncestor", err)
		return
	}
	ctx.JSON(http.StatusOK, &api.CommitAncestry{Ancestor: a, Descendant: b, IsAncestor: is})
}

// GetMergeBase returns the best common ancestor of two commits
func GetMergeBase(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/git/merge-base repository repoGetMergeBase
	// ---
	// summary: Get the best common ancestor of two commits
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: base
	//   in: query
	//   description: commit, branch or tag
	//   type: string
	//   required: true
	// - name: head
	//   in: query
	//   description: commit, branch or tag
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/MergeBase"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/EmptyRepository"
	//   "422":
	//     "$ref": "#/responses/validationError"

	a, b, ok := historyCommitPair(ctx, "base", "head")
	if !ok {
		return
	}
	base, err := ctx.Repo().GitRepo.MergeBaseOf(a, b)
	if err != nil {
		historyError(ctx, ctx, "MergeBaseOf", err)
		return
	}
	ctx.JSON(http.StatusOK, &api.MergeBase{Base: a, Head: b, MergeBase: base})
}

// historyCommitPair resolves two required refs to commit IDs.
func historyCommitPair(ctx *context.APIContext, first, second string) (string, string, bool) {
	if !historyRepoReady(ctx) {
		return "", "", false
	}
	refs := [2]string{ctx.FormTrim(first), ctx.FormTrim(second)}
	if refs[0] == "" || refs[1] == "" {
		ctx.Error(http.StatusUnprocessableEntity, "", first+" and "+second+" are required")
		return "", "", false
	}
	var ids [2]string
	for i, ref := range refs {
		commit := historyCommit(ctx, ctx.Repo().GitRepo, ref)
		if commit == nil {
			return "", "", false
		}
		ids[i] = commit.ID.String()
	}
	return ids[0], ids[1], true
}

// GetFileContentsBatch reads many files and directories at one commit
func GetFileContentsBatch(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/file-contents repository repoGetFileContentsBatch
	// ---
	// summary: Read many files and directories at one commit
	// description: All paths are read at the commit the ref points to when the request starts, and a path asked for
	//   again (also spelled differently, as `./a`) is answered once, under its first spelling. File contents count
	//   against the API's maximum blob size in the order asked; a file that
	//   doesn't fit in what is left comes without content (`content_omitted`), while smaller later files still get
	//   theirs. An LFS file is returned as its pointer text. A directory lists its entries, at most the API's tree
	//   page size.
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: ref
	//   in: query
	//   description: "The name of the commit/branch/tag. Default the repository’s default branch"
	//   type: string
	// - name: path
	//   in: query
	//   description: paths to read, at most the API's maximum page size (mind the URL length)
	//   type: array
	//   items:
	//     type: string
	//   collectionFormat: multi
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/FileContentsBatch"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/EmptyRepository"
	//   "422":
	//     "$ref": "#/responses/validationError"

	paths := ctx.FormStrings("path")
	if len(paths) == 0 || len(paths) > setting.API.MaxResponseItems {
		ctx.Error(http.StatusUnprocessableEntity, "", fmt.Sprintf("give between 1 and %d paths", setting.API.MaxResponseItems))
		return
	}
	if !historyRepoReady(ctx) {
		return
	}
	repo := ctx.Repo().Repository

	// one deadline for the whole read: a repository of its own, so that every git command of it (cat-file, the
	// last commit of each path) runs under it
	gitCtx, cancel := stdctx.WithTimeout(ctx, git.HistoryTimeout)
	defer cancel()
	gitRepo, err := gitrepo.OpenRepository(gitCtx, repo)
	if err != nil {
		historyError(ctx, gitCtx, "OpenRepository", err)
		return
	}
	defer gitRepo.Close()
	gitCtx = stdctx.WithValue(gitCtx, gitrepo.RepositoryContextKey, gitRepo)

	commit := historyCommit(ctx, gitRepo, ctx.FormTrim("ref"))
	if commit == nil {
		return
	}
	sha := commit.ID.String()

	result := &api.FileContentsBatch{SHA: sha, Files: make([]*api.FileContentsItem, 0, len(paths))}
	budget := setting.API.DefaultMaxBlobSize
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		treePath := files_service.CleanUploadFileName(p)
		valid := treePath != "" || p == ""
		if valid && seen[treePath] {
			continue // the same path spelled again: read and charged once
		}
		seen[treePath] = valid
		item := &api.FileContentsItem{Path: p}
		result.Files = append(result.Files, item)

		if !valid {
			item.Error = "invalid_path"
			continue
		}
		entry, err := commit.GetTreeEntryByPath(treePath)
		if git.IsErrNotExist(err) && gitCtx.Err() == nil {
			item.Error = "not_found"
			continue
		} else if err != nil {
			historyError(ctx, gitCtx, "GetTreeEntryByPath", err)
			return
		}
		omit := false
		if entry.IsRegular() || entry.IsExecutable() {
			if entry.Size() > budget {
				omit = true
			} else {
				budget -= entry.Size()
			}
		}
		contents, err := files_service.GetContents(gitCtx, repo, treePath, sha, omit)
		if err != nil {
			if models.IsErrFilenameInvalid(err) {
				item.Error = "invalid_path"
				continue
			}
			historyError(ctx, gitCtx, "GetContents", err)
			return
		}
		item.Contents, item.ContentOmitted = contents, omit
		if entry.IsDir() {
			if item.Entries, item.EntriesTruncated, err = treeEntries(commit, repo.APIURL(), treePath); err != nil {
				historyError(ctx, gitCtx, "treeEntries", err)
				return
			}
		}
	}
	ctx.JSON(http.StatusOK, result)
}

// treeEntries lists a directory's entries (paths from the repository root), at most DefaultGitTreesPerPage.
func treeEntries(commit *git.Commit, apiURL, treePath string) ([]*api.GitEntry, bool, error) {
	tree, err := commit.SubTree(treePath)
	if err != nil {
		return nil, false, err
	}
	entries, err := tree.ListEntries()
	if err != nil {
		return nil, false, err
	}
	truncated := len(entries) > setting.API.DefaultGitTreesPerPage
	if truncated {
		entries = entries[:setting.API.DefaultGitTreesPerPage]
	}
	result := make([]*api.GitEntry, 0, len(entries))
	for _, e := range entries {
		ge := &api.GitEntry{
			Path: path.Join(treePath, e.Name()),
			Mode: fmt.Sprintf("%06o", e.Mode()),
			Type: e.Type(),
			Size: e.Size(),
			SHA:  e.ID.String(),
		}
		switch {
		case e.IsDir():
			ge.URL = apiURL + "/git/trees/" + util.PathEscapeSegments(ge.SHA)
		case !e.IsSubmodule():
			ge.URL = apiURL + "/git/blobs/" + util.PathEscapeSegments(ge.SHA)
		}
		result = append(result, ge)
	}
	return result, truncated, nil
}

// getFollowedCommits is GET /commits?path=&follow=true: the history of one file across renames. git can't count it
// cheaply, so the answer has X-HasMore but no total.
func getFollowedCommits(ctx *context.APIContext, sha, treePath, not string, page, pageSize int) {
	if not != "" {
		ctx.Error(http.StatusUnprocessableEntity, "", "follow can't be combined with not")
		return
	}
	if treePath = files_service.CleanUploadFileName(treePath); treePath == "" || treePath == "." {
		ctx.Error(http.StatusUnprocessableEntity, "", "invalid path")
		return
	}
	if page-1 > MaxFollowSkip/max(pageSize, 1) { // before multiplying: a huge page would overflow
		ctx.Error(http.StatusUnprocessableEntity, "", fmt.Sprintf("with follow, a page can skip at most %d commits", MaxFollowSkip))
		return
	}
	skip := (page - 1) * pageSize
	if !common.ChargeHeavyAPI(ctx) {
		return
	}
	commit := historyCommit(ctx, ctx.Repo().GitRepo, sha)
	if commit == nil {
		return
	}
	commits, hasMore, err := ctx.Repo().GitRepo.CommitsByFileFollow(commit.ID.String(), treePath, skip, pageSize)
	if err != nil {
		historyError(ctx, ctx, "CommitsByFileFollow", err)
		return
	}
	if page == 1 && len(commits) == 0 {
		ctx.NotFound("CommitsByFileFollow", nil)
		return
	}

	userCache := make(map[string]*user_model.User)
	apiCommits := make([]*api.Commit, len(commits))
	for i, c := range commits {
		if apiCommits[i], err = convert.ToCommit(ctx, ctx.Repo().Repository, ctx.Repo().GitRepo, c, userCache, convert.ParseCommitOptions(ctx)); err != nil {
			ctx.ServerError("toCommit", err)
			return
		}
	}
	ctx.RespHeader().Set("X-Page", strconv.Itoa(page))
	ctx.RespHeader().Set("X-PerPage", strconv.Itoa(pageSize))
	ctx.RespHeader().Set("X-HasMore", strconv.FormatBool(hasMore))
	ctx.AppendAccessControlExposeHeaders("X-Page", "X-PerPage", "X-HasMore")
	ctx.JSON(http.StatusOK, &apiCommits)
}
