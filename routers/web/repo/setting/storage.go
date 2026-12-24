// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"

	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/base"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	"forgejo.org/services/repomove"
)

const (
	tplStorage      base.TplName = "repo/settings/storage"
	tplStorageInner base.TplName = "repo/settings/storage_moves"

	// htmxStopPolling answers a poll whose content no longer changes: htmx swaps it in and stops polling
	htmxStopPolling = 286
)

// storageShare is a share the page offers as a move target.
type storageShare struct {
	ID      string
	Project string // the project's name, for a p- share
}

// Storage shows where the repository's git data is, its moves with their progress, and a form to move it.
func Storage(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("repo.settings.storage")
	ctx.Data["PageIsSettingsStorage"] = true

	moves, err := repo_model.FindRepoMoves(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		ctx.ServerError("FindRepoMoves", err)
		return
	}
	ctx.Data["Moves"] = moves
	active := len(moves) > 0 && moves[0].IsActive()
	ctx.Data["MoveActive"] = active
	ctx.Data["ShowMoveErrors"] = ctx.Doer.IsAdmin // an error can hold paths of the server
	ctx.Data["RepoBytes"] = ctx.Repo.Repository.GitSize + ctx.Repo.Repository.WikiSize
	if ctx.FormBool("list_inner") {
		status := http.StatusOK
		if !active {
			status = htmxStopPolling
		}
		ctx.HTML(status, tplStorageInner)
		return
	}

	shares, err := storageShares(ctx, ctx.Repo.Repository)
	if err != nil {
		ctx.ServerError("storageShares", err)
		return
	}
	ctx.Data["Shares"] = shares
	ctx.HTML(http.StatusOK, tplStorage)
}

// storageShares lists the by-id shares of the repository's owner, other than the repository's own, that the doer may
// move it to (the rules of repomove.Start): the user's own share, or, where the doer may create repositories in the
// organization, its direct share and the share of each project the doer can see. Site admins move elsewhere with the
// API.
func storageShares(ctx *context.Context, repo *repo_model.Repository) ([]storageShare, error) {
	var shares []storageShare
	doer := ctx.Doer
	if !repo.Owner.IsOrganization() {
		if doer.ID == repo.OwnerID {
			shares = append(shares, storageShare{ID: fmt.Sprintf("u-%d", repo.OwnerID)})
		}
	} else {
		if !doer.IsAdmin {
			if ok, err := organization.CanCreateOrgRepo(ctx, repo.OwnerID, doer.ID); err != nil || !ok {
				return nil, err
			}
		}
		shares = append(shares, storageShare{ID: fmt.Sprintf("o-%d-direct", repo.OwnerID)})
		groups, _, err := repo_model.FindVisibleRepoGroups(ctx, doer, repo.OwnerID, "", db.ListOptions{})
		if err != nil {
			return nil, err
		}
		for _, g := range groups {
			shares = append(shares, storageShare{ID: fmt.Sprintf("p-%d", g.ID), Project: g.Name})
		}
	}
	own := shares[:0]
	for _, s := range shares {
		if s.ID != repo.StorageShare {
			own = append(own, s)
		}
	}
	return own, nil
}

// StoragePost starts a move of the repository to the share of the form.
func StoragePost(ctx *context.Context) {
	_, err := repomove.Start(ctx, ctx.Doer, ctx.Repo.Repository, ctx.FormString("target_share"), ctx.FormBool("read_only"))
	storageDone(ctx, err, ctx.Tr("repo.settings.storage.started"))
}

// StorageCancel cancels a move of the repository before its switch.
func StorageCancel(ctx *context.Context) {
	_, err := repomove.Cancel(ctx, ctx.Repo.Repository, ctx.ParamsInt64(":id"))
	storageDone(ctx, err, ctx.Tr("repo.settings.storage.cancelled"))
}

// StorageRollback moves the repository back to where a done move took it from.
func StorageRollback(ctx *context.Context) {
	_, err := repomove.Rollback(ctx, ctx.Doer, ctx.Repo.Repository, ctx.ParamsInt64(":id"))
	storageDone(ctx, err, ctx.Tr("repo.settings.storage.rolled_back"))
}

func storageDone(ctx *context.Context, err error, success template.HTML) {
	if refused, ok := errors.AsType[repomove.ErrMoveRefused](err); ok {
		ctx.Flash.Error(ctx.Tr("repo.settings.storage.refused", refused.Reason)) // Tr escapes the reason
	} else if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound("GetRepoMove", err)
		return
	} else if err != nil {
		ctx.ServerError("repomove", err)
		return
	} else {
		ctx.Flash.Success(success)
	}
	ctx.Redirect(ctx.Repo.RepoLink + "/settings/storage")
}
