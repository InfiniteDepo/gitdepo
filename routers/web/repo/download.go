// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2018 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bytes"
	"io"

	git_model "forgejo.org/models/git"
	"forgejo.org/modules/git"
	"forgejo.org/modules/httpcache"
	"forgejo.org/modules/lfs"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/util"
	"forgejo.org/routers/common"
	"forgejo.org/services/context"
	files_service "forgejo.org/services/repository/files"
)

// serveFileOrLFS serves a file, or the LFS object it points to
func serveFileOrLFS(ctx *context.Context, file *files_service.File) error {
	if httpcache.HandleGenericETagTimeCache(ctx.Req, ctx.Resp, `"`+file.ID+`"`, &file.LastModified) {
		return nil
	}

	content, err := file.Open()
	if err != nil {
		return err
	}
	head := make([]byte, lfs.BlobSizeCutoff)
	n, err := util.ReadAtMost(content, head)
	if err != nil {
		return err
	}
	head = head[:n]

	if pointer, _ := lfs.ReadPointerFromBuffer(head); pointer.IsValid() {
		if meta, _ := git_model.GetLFSMetaObjectByOid(ctx, ctx.Repo.Repository.ID, pointer.Oid); meta != nil {
			if httpcache.HandleGenericETagCache(ctx.Req, ctx.Resp, `"`+pointer.Oid+`"`) {
				return nil
			}

			if setting.LFS.Storage.ServeDirect() {
				// If we have a signed url (S3, object storage, blob storage), redirect to this directly.
				u, err := storage.LFS.URL(pointer.RelativePath(), file.Name, nil)
				if u != nil && err == nil {
					ctx.Redirect(u.String())
					return nil
				}
			}

			lfsDataRc, err := lfs.ReadMetaObject(meta.Pointer)
			if err != nil {
				return err
			}
			defer func() {
				if err := lfsDataRc.Close(); err != nil {
					log.Error("serveFileOrLFS: Close: %v", err)
				}
			}()
			common.ServeContentByReadSeeker(ctx.Base, ctx.Repo.TreePath, &file.LastModified, lfsDataRc)
			return nil
		}
	}

	common.ServeContentByReader(ctx.Base, ctx.Repo.TreePath, file.Size, io.MultiReader(bytes.NewReader(head), content))
	return nil
}

// openFile returns the file the request names, or nil once it has answered that there is none. The caller closes it.
func openFile(ctx *context.Context) *files_service.File {
	file, err := files_service.OpenFile(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.Commit.ID.String(), ctx.Repo.TreePath)
	if git.IsErrNotExist(err) {
		ctx.NotFound("OpenFile", err)
		return nil
	} else if err != nil {
		ctx.ServerError("OpenFile", err)
		return nil
	}
	return file
}

// SingleDownload download a file by repos path
func SingleDownload(ctx *context.Context) {
	file := openFile(ctx)
	if file == nil {
		return
	}
	defer file.Close()

	if err := common.ServeFile(ctx.Base, ctx.Repo.TreePath, file); err != nil {
		ctx.ServerError("ServeFile", err)
		return
	}
	common.RecordDownload(ctx.Base, ctx.Repo.Repository, "raw", ctx.Repo.TreePath)
}

// SingleDownloadOrLFS download a file by repos path redirecting to LFS if necessary
func SingleDownloadOrLFS(ctx *context.Context) {
	file := openFile(ctx)
	if file == nil {
		return
	}
	defer file.Close()

	if err := serveFileOrLFS(ctx, file); err != nil {
		ctx.ServerError("serveFileOrLFS", err)
		return
	}
	common.RecordDownload(ctx.Base, ctx.Repo.Repository, "raw", ctx.Repo.TreePath)
}

// openBlob returns the blob the request names by its ID, or nil once it has answered that there is none. The caller
// closes it.
func openBlob(ctx *context.Context) *files_service.File {
	file, err := files_service.OpenBlob(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Params("sha"), "")
	if git.IsErrNotExist(err) {
		ctx.NotFound("OpenBlob", nil)
		return nil
	} else if err != nil {
		ctx.ServerError("OpenBlob", err)
		return nil
	}
	return file
}

// DownloadByID download a file by sha1 ID
func DownloadByID(ctx *context.Context) {
	file := openBlob(ctx)
	if file == nil {
		return
	}
	defer file.Close()
	if err := common.ServeFile(ctx.Base, ctx.Repo.TreePath, file); err != nil {
		ctx.ServerError("ServeBlob", err)
		return
	}
	common.RecordDownload(ctx.Base, ctx.Repo.Repository, "raw", ctx.Repo.TreePath)
}

// DownloadByIDOrLFS download a file by sha1 ID taking account of LFS
func DownloadByIDOrLFS(ctx *context.Context) {
	file := openBlob(ctx)
	if file == nil {
		return
	}
	defer file.Close()
	if err := serveFileOrLFS(ctx, file); err != nil {
		ctx.ServerError("ServeBlob", err)
		return
	}
	common.RecordDownload(ctx.Base, ctx.Repo.Repository, "raw", ctx.Repo.TreePath)
}
