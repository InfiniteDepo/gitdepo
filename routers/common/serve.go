// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"io"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/httpcache"
	"forgejo.org/modules/httplib"
	"forgejo.org/modules/log"
	"forgejo.org/services/context"
	files_service "forgejo.org/services/repository/files"
)

// ServeBlob download a git.Blob
func ServeBlob(ctx *context.Base, filePath string, blob *git.Blob, lastModified *time.Time) error {
	if httpcache.HandleGenericETagTimeCache(ctx.Req, ctx.Resp, `"`+blob.ID.String()+`"`, lastModified) {
		return nil
	}

	dataRc, err := blob.DataAsync()
	if err != nil {
		return err
	}
	defer func() {
		if err = dataRc.Close(); err != nil {
			log.Error("ServeBlob: Close: %v", err)
		}
	}()

	httplib.ServeContentByReader(ctx.Req, ctx.Resp, filePath, blob.Size(), dataRc)
	return nil
}

// ServeFile serves a file of a repository, or answers that the client already has it.
func ServeFile(ctx *context.Base, filePath string, file *files_service.File) error {
	if httpcache.HandleGenericETagTimeCache(ctx.Req, ctx.Resp, `"`+file.ID+`"`, &file.LastModified) {
		return nil
	}
	content, err := file.Open()
	if err != nil {
		return err
	}
	httplib.ServeContentByReader(ctx.Req, ctx.Resp, filePath, file.Size, content)
	return nil
}

func ServeContentByReader(ctx *context.Base, filePath string, size int64, reader io.Reader) {
	httplib.ServeContentByReader(ctx.Req, ctx.Resp, filePath, size, reader)
}

func ServeContentByReadSeeker(ctx *context.Base, filePath string, modTime *time.Time, reader io.ReadSeeker) {
	httplib.ServeContentByReadSeeker(ctx.Req, ctx.Resp, filePath, modTime, reader)
}
