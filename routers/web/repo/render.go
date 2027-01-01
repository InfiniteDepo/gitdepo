// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"path"

	"forgejo.org/modules/charset"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/markup"
	"forgejo.org/modules/markup/drawio"
	"forgejo.org/modules/setting"
	"forgejo.org/services/context"
	files_service "forgejo.org/services/repository/files"
)

// RenderFile renders a file by repos path
func RenderFile(ctx *context.Context) {
	// the view of the file, which its page has just read: on a routed share the Git pod reads it, or the cache has it
	view, err := files_service.OpenView(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.CommitID, ctx.Repo.TreePath, "", false)
	if err == nil && view.Kind != git.ViewFile {
		view.Close()
		err = git.ErrNotExist{RelPath: ctx.Repo.TreePath}
	}
	if err != nil {
		if git.IsErrNotExist(err) {
			ctx.NotFound("OpenView", err)
		} else {
			ctx.ServerError("OpenView", err)
		}
		return
	}
	defer view.Close()
	content, err := view.Content()
	if err != nil {
		ctx.ServerError("Content", err)
		return
	}

	// the view closes its content; sniffFile closes what it is given when it puts an LFS object in its place
	buf, dataRc, fInfo, err := sniffFile(ctx, ctx.Repo.Repository.ID, io.NopCloser(content), path.Base(ctx.Repo.TreePath), view.File.Size)
	if err != nil {
		ctx.ServerError("getFileReader", err)
		return
	}
	defer dataRc.Close()

	rd := charset.ToUTF8WithFallbackReader(io.MultiReader(bytes.NewReader(buf), dataRc), charset.ConvertOpts{})
	ctx.Resp.Header().Add("Content-Security-Policy", "frame-src 'self'; sandbox allow-scripts")

	markupType := markup.Type(path.Base(ctx.Repo.TreePath))
	if markupType == (drawio.Renderer{}).Name() {
		// keep the draw.io viewer from fetching anything outside Forgejo
		scriptSrc := "'self' 'unsafe-inline'"
		if u, err := url.Parse(setting.StaticURLPrefix); err == nil && u.Host != "" {
			scriptSrc += " " + u.Scheme + "://" + u.Host
		}
		ctx.Resp.Header().Add("Content-Security-Policy", "default-src 'none'; script-src "+scriptSrc+"; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:")
	}
	if markupType == "" {
		if fInfo.isTextFile {
			_, _ = io.Copy(ctx.Resp, rd)
		} else {
			http.Error(ctx.Resp, "Unsupported file type render", http.StatusInternalServerError)
		}
		return
	}

	err = markup.Render(&markup.RenderContext{
		Ctx:          ctx,
		RelativePath: ctx.Repo.TreePath,
		Links: markup.Links{
			Base:       ctx.Repo.RepoLink,
			BranchPath: ctx.Repo.BranchNameSubURL(),
			TreePath:   path.Dir(ctx.Repo.TreePath),
		},
		Metas:            ctx.Repo.Repository.ComposeDocumentMetas(ctx),
		GitRepo:          ctx.Repo.GitRepo,
		InStandalonePage: true,
	}, rd, ctx.Resp)
	if err != nil {
		log.Error("Failed to render file %q: %v", ctx.Repo.TreePath, err)
		http.Error(ctx.Resp, "Failed to render file", http.StatusInternalServerError)
		return
	}
}
