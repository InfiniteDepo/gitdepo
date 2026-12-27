// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package utils

import (
	"errors"
	"io"
	"net/http"

	actions_model "forgejo.org/models/actions"
	quota_model "forgejo.org/models/quota"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
)

// The bodies of the secure file routes of a repository (ownerID 0) and of an organization (repoID 0). They return
// metadata only, never the content.

func toAPISecureFile(f *actions_model.ActionSecureFile) *api.ActionSecureFile {
	a := &api.ActionSecureFile{
		Name:         f.Name,
		Description:  f.Description,
		Size:         f.Size,
		SHA256:       f.SHA256,
		UploadedByID: f.UploadedByID,
		Created:      f.CreatedUnix.AsTime(),
		Updated:      f.UpdatedUnix.AsTime(),
	}
	if f.LastUsedUnix != 0 {
		t := f.LastUsedUnix.AsTime()
		a.LastUsed = &t
	}
	return a
}

func secureFileError(ctx *context.APIContext, err error) {
	switch {
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err)
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	default:
		ctx.InternalServerError(err)
	}
}

// ListSecureFiles answers the metadata of the scope's secure files.
func ListSecureFiles(ctx *context.APIContext, ownerID, repoID int64) {
	files, count, err := actions_model.FindSecureFiles(ctx, ownerID, repoID, GetListOptions(ctx))
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	res := make([]*api.ActionSecureFile, len(files))
	for i, f := range files {
		res[i] = toAPISecureFile(f)
	}
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, res)
}

// GetSecureFile answers the metadata of the scope's secure file {filename}.
func GetSecureFile(ctx *context.APIContext, ownerID, repoID int64) {
	f, err := actions_model.GetSecureFile(ctx, ownerID, repoID, ctx.Params("filename"), false)
	if err != nil {
		secureFileError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, toAPISecureFile(f))
}

// PutSecureFile uploads or replaces the scope's secure file {filename} from the multipart field "file".
func PutSecureFile(ctx *context.APIContext, ownerID, repoID int64) {
	name := ctx.Params("filename")
	if err := actions_model.ValidateSecureFileName(name); err != nil {
		secureFileError(ctx, err)
		return
	}
	// the files count against the owner's quota (assets)
	owner := ctx.Repo().Owner
	if repoID == 0 {
		owner = ctx.Org().Organization.AsUser()
	}
	if !ctx.CheckQuota(quota_model.LimitSubjectSizeAssetsAll, owner.ID, owner.Name) {
		return
	}
	file, _, err := ctx.Req.FormFile("file")
	if err != nil {
		ctx.Error(http.StatusUnprocessableEntity, "", "the multipart field \"file\" is missing")
		return
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, setting.Actions.SecureFileMaxSize+1))
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	f, created, err := actions_model.PutSecureFile(ctx, ownerID, repoID, name, ctx.FormString("description"), content, ctx.Doer().ID)
	if err != nil {
		secureFileError(ctx, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	ctx.JSON(status, toAPISecureFile(f))
}

// DeleteSecureFile deletes the scope's secure file {filename}.
func DeleteSecureFile(ctx *context.APIContext, ownerID, repoID int64) {
	if err := actions_model.DeleteSecureFile(ctx, ownerID, repoID, ctx.Params("filename")); err != nil {
		secureFileError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
