// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"io"
	"net/http"
	"strings"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	quota_model "forgejo.org/models/quota"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
)

// The secure files of a repository or an organization (Settings > Actions > Secure files). Users have none: the
// routes are only mounted for repositories and organizations.

func secureFilesCtx(ctx *context.Context) *secretsCtx {
	sCtx, err := getSecretsCtx(ctx)
	if err != nil {
		ctx.ServerError("getSecretsCtx", err)
		return nil
	}
	if sCtx == nil || ctx.Written() {
		return nil
	}
	if sCtx.IsUser {
		ctx.NotFound("secure files", nil)
		return nil
	}
	return sCtx
}

func SecureFiles(ctx *context.Context) {
	sCtx := secureFilesCtx(ctx)
	if sCtx == nil {
		return
	}
	ctx.Data["Title"] = ctx.Tr("actions.actions")
	ctx.Data["PageType"] = "secure_files"
	ctx.Data["PageIsSharedSettingsSecureFiles"] = true
	files, _, err := actions_model.FindSecureFiles(ctx, sCtx.OwnerID, sCtx.RepoID, db.ListOptions{})
	if err != nil {
		ctx.ServerError("FindSecureFiles", err)
		return
	}
	ctx.Data["SecureFiles"] = files
	ctx.Data["SecureFileMaxSize"] = setting.Actions.SecureFileMaxSize
	ctx.HTML(http.StatusOK, sCtx.SecretsTemplate)
}

// SecureFilePost uploads a file, or replaces the one of that name.
func SecureFilePost(ctx *context.Context) {
	sCtx := secureFilesCtx(ctx)
	if sCtx == nil {
		return
	}
	// the files count against the owner's quota (assets)
	owner := ctx.ContextUser
	if sCtx.IsRepo {
		owner = ctx.Repo.Owner
	}
	if !ctx.CheckQuota(quota_model.LimitSubjectSizeAssetsAll, owner.ID, owner.Name) {
		return
	}
	link := ctx.Link
	name := ctx.FormString("name")
	file, _, err := ctx.Req.FormFile("file")
	if err != nil {
		ctx.Flash.Error(ctx.Tr("actions.secure_files.no_file"))
		ctx.Redirect(link)
		return
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, setting.Actions.SecureFileMaxSize+1))
	if err != nil {
		ctx.ServerError("ReadAll", err)
		return
	}
	f, _, err := actions_model.PutSecureFile(ctx, sCtx.OwnerID, sCtx.RepoID, name, ctx.FormString("description"), content, ctx.Doer.ID)
	switch {
	case errors.Is(err, actions_model.ErrSecureFileInvalidName):
		ctx.Flash.Error(ctx.Tr("actions.secure_files.invalid_name"))
	case errors.Is(err, actions_model.ErrSecureFileEmpty):
		ctx.Flash.Error(ctx.Tr("actions.secure_files.empty"))
	case errors.Is(err, actions_model.ErrSecureFileTooLarge):
		ctx.Flash.Error(ctx.Tr("actions.secure_files.too_large", setting.Actions.SecureFileMaxSize>>10))
	case errors.Is(err, actions_model.ErrSecureFilesFull):
		ctx.Flash.Error(ctx.Tr("actions.secure_files.full", setting.Actions.SecureFilesMaxPerScope))
	case err != nil:
		log.Error("PutSecureFile: %v", err)
		ctx.Flash.Error(ctx.Tr("actions.secure_files.upload_failed"))
	default:
		ctx.Flash.Success(ctx.Tr("actions.secure_files.uploaded", f.Name))
	}
	ctx.Redirect(link)
}

func SecureFileDeletePost(ctx *context.Context) {
	sCtx := secureFilesCtx(ctx)
	if sCtx == nil {
		return
	}
	err := actions_model.DeleteSecureFile(ctx, sCtx.OwnerID, sCtx.RepoID, ctx.Params("filename"))
	if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound("DeleteSecureFile", err)
		return
	} else if err != nil {
		ctx.ServerError("DeleteSecureFile", err)
		return
	}
	ctx.Flash.Success(ctx.Tr("actions.secure_files.deleted"))
	ctx.JSONRedirect(strings.TrimSuffix(sCtx.RedirectLink, "secrets") + "secure_files")
}
