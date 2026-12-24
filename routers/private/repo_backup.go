// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"errors"
	"net/http"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/modules/util"
	app_context "forgejo.org/services/context"
	"forgejo.org/services/pullexport"
	"forgejo.org/services/secretpurge"
)

// repoBackupError answers err of a pull request export or import or of a purge.
func repoBackupError(ctx *app_context.PrivateContext, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, util.ErrNotExist):
		status = http.StatusNotFound
	case errors.Is(err, util.ErrInvalidArgument):
		status = http.StatusBadRequest
	case errors.Is(err, secretpurge.ErrBusy), errors.Is(err, secretpurge.ErrMoving), errors.As(err, new(repo_model.ErrSwitchingStorage)):
		status = http.StatusConflict
	}
	msg := util.StripControl(err.Error())
	ctx.JSON(status, private.Response{Err: msg, UserMsg: msg})
}

// decodeRepo reads the request into params and returns the repository it names.
func decodeRepo(ctx *app_context.PrivateContext, params any, name func() string) *repo_model.Repository {
	if err := json.NewDecoder(ctx.Req.Body).Decode(params); err != nil {
		ctx.JSON(http.StatusBadRequest, private.Response{UserMsg: "invalid request"})
		return nil
	}
	repo, err := repo_model.GetRepositoryByFullName(ctx, name())
	if err != nil {
		repoBackupError(ctx, err)
		return nil
	}
	return repo
}

// PullExport answers `admin pull-export` with the repository's pull request document.
func PullExport(ctx *app_context.PrivateContext) {
	var params private.PullExportParams
	repo := decodeRepo(ctx, &params, func() string { return params.Repo })
	if repo == nil {
		return
	}
	doc, err := pullexport.Export(ctx, repo)
	if err != nil {
		repoBackupError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, doc)
}

// PullImport answers `admin pull-import`: it restores the document into the repository.
func PullImport(ctx *app_context.PrivateContext) {
	var params private.PullExportParams
	repo := decodeRepo(ctx, &params, func() string { return params.Repo })
	if repo == nil {
		return
	}
	doc := new(pullexport.Document)
	if err := json.Unmarshal(params.Document, doc); err != nil {
		ctx.JSON(http.StatusBadRequest, private.Response{UserMsg: "the document is not valid JSON"})
		return
	}
	report, err := pullexport.Import(ctx, repo, doc)
	if err != nil {
		repoBackupError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, report)
}

// SecretPurge answers `admin secret-purge`.
func SecretPurge(ctx *app_context.PrivateContext) {
	var params private.SecretPurgeParams
	repo := decodeRepo(ctx, &params, func() string { return params.Repo })
	if repo == nil {
		return
	}
	report, err := secretpurge.Purge(ctx, repo, secretpurge.Options{
		Objects: params.Objects, DryRun: !params.Run, DropExportChains: params.DropExportChains,
	})
	if err != nil {
		repoBackupError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, report)
}
