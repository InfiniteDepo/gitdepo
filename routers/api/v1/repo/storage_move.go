// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"net/http"

	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/context"
	"forgejo.org/services/repomove"
)

// toRepoStorageMove converts m for doer. The error of a failed move can hold paths of the server, so only site admins
// read it; anyone else gets repo_model.MoveFailedMessage.
func toRepoStorageMove(doer *user_model.User, m *repo_model.RepoMove) *api.RepoStorageMove {
	r := &api.RepoStorageMove{
		ID: m.ID, State: m.State, SourceShare: m.SourceShare, TargetShare: m.TargetShare, RollbackOf: m.RollbackOf, ReadOnly: m.ReadOnly, ProjectID: m.GroupID,
		Rounds: m.Rounds, BytesCopied: m.BytesCopied, Error: m.Error, Created: m.Created.AsTime(), Updated: m.Updated.AsTime(),
	}
	if r.Error != "" && !doer.IsAdmin {
		r.Error = repo_model.MoveFailedMessage
	}
	if m.Finished != 0 {
		t := m.Finished.AsTime()
		r.Finished = &t
	}
	if m.RetainUntil != 0 {
		t := m.RetainUntil.AsTime()
		r.RetainUntil = &t
	}
	return r
}

func storageMoveError(ctx *context.APIContext, err error) {
	if refused, ok := errors.AsType[repomove.ErrMoveRefused](err); ok {
		ctx.Error(http.StatusConflict, "", refused.Reason)
		return
	}
	if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound()
		return
	}
	ctx.InternalServerError(err)
}

// ListStorageMoves lists the storage moves of a repository
func ListStorageMoves(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/storage/moves repository repoListStorageMoves
	// ---
	// summary: List the moves of a repository to other storage locations, newest first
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
	// responses:
	//   "200":
	//     "$ref": "#/responses/RepoStorageMoveList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	moves, err := repo_model.FindRepoMoves(ctx, ctx.Repo().Repository.ID)
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	list := make([]*api.RepoStorageMove, 0, len(moves))
	for _, m := range moves {
		list = append(list, toRepoStorageMove(ctx.Doer(), m))
	}
	ctx.JSON(http.StatusOK, list)
}

// GetStorageMove shows the state of a storage move of a repository
func GetStorageMove(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/storage/moves/{id} repository repoGetStorageMove
	// ---
	// summary: Get the state of a move of a repository to another storage location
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
	// - name: id
	//   in: path
	//   description: id of the move
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/RepoStorageMove"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	m, err := repo_model.GetRepoMove(ctx, ctx.Repo().Repository.ID, ctx.ParamsInt64(":id"))
	if err != nil {
		storageMoveError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, toRepoStorageMove(ctx.Doer(), m))
}

// CreateStorageMove starts moving a repository to another storage location
func CreateStorageMove(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/storage/moves repository repoCreateStorageMove
	// ---
	// summary: Start moving a repository to another storage location
	// description: The repository is copied while it stays usable, then switched over; changes of its git data wait
	//   for the switch. The doer must be an administrator of the repository and allowed to create repositories where
	//   the target share belongs.
	// consumes:
	// - application/json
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
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/CreateRepoStorageMoveOption"
	// responses:
	//   "202":
	//     "$ref": "#/responses/RepoStorageMove"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	opts := web.GetForm(ctx).(*api.CreateRepoStorageMoveOption)
	m, err := repomove.Start(ctx, ctx.Doer(), ctx.Repo().Repository, opts.TargetShare, opts.ReadOnly)
	if err != nil {
		storageMoveError(ctx, err)
		return
	}
	ctx.JSON(http.StatusAccepted, toRepoStorageMove(ctx.Doer(), m))
}

// CancelStorageMove cancels a storage move before its switch
func CancelStorageMove(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/storage/moves/{id}/cancel repository repoCancelStorageMove
	// ---
	// summary: Cancel a move of a repository to another storage location before its switch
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
	// - name: id
	//   in: path
	//   description: id of the move
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "202":
	//     "$ref": "#/responses/RepoStorageMove"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	m, err := repomove.Cancel(ctx, ctx.Repo().Repository, ctx.ParamsInt64(":id"))
	if err != nil {
		storageMoveError(ctx, err)
		return
	}
	ctx.JSON(http.StatusAccepted, toRepoStorageMove(ctx.Doer(), m))
}

// RollbackStorageMove moves a repository back to where a done move took it from
func RollbackStorageMove(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/storage/moves/{id}/rollback repository repoRollbackStorageMove
	// ---
	// summary: Move a repository back to where a done move took it from, while its old copy is kept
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
	// - name: id
	//   in: path
	//   description: id of the done move to roll back
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "202":
	//     "$ref": "#/responses/RepoStorageMove"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	m, err := repomove.Rollback(ctx, ctx.Doer(), ctx.Repo().Repository, ctx.ParamsInt64(":id"))
	if err != nil {
		storageMoveError(ctx, err)
		return
	}
	ctx.JSON(http.StatusAccepted, toRepoStorageMove(ctx.Doer(), m))
}
