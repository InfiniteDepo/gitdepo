// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"
	"strings"

	repo_model "forgejo.org/models/repo"
	api "forgejo.org/modules/structs"
	"forgejo.org/services/context"
	indexer_service "forgejo.org/services/indexer"
)

// GetCodeSearchStatus returns the state of the code search index
func GetCodeSearchStatus(ctx *context.APIContext) {
	// swagger:operation GET /admin/code_search admin adminGetCodeSearchStatus
	// ---
	// summary: Get the state of the code search index
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/CodeSearchIndexStatus"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     description: code search is not enabled
	status, err := indexer_service.GetCodeIndexStatus(ctx)
	if errors.Is(err, indexer_service.ErrCodeSearchDisabled) {
		ctx.NotFound()
		return
	} else if err != nil {
		ctx.InternalServerError(err)
		return
	}
	ctx.JSON(http.StatusOK, &api.CodeSearchIndexStatus{
		Type:         status.Type,
		Available:    status.Available,
		Repositories: status.Repositories,
		Indexed:      status.Indexed,
		Queued:       status.Queued,
		Orphans:      status.Orphans,
	})
}

// PostCodeSearchReindex queues one repository, or all, for a full code search reindex
func PostCodeSearchReindex(ctx *context.APIContext) {
	// swagger:operation POST /admin/code_search/reindex admin adminCodeSearchReindex
	// ---
	// summary: Drop repositories from the code search index and index them again from scratch
	// produces:
	// - application/json
	// parameters:
	// - name: repo
	//   in: query
	//   description: the repository, as owner/name or owner/project/name; every repository if not given
	//   type: string
	// responses:
	//   "202":
	//     "$ref": "#/responses/CodeSearchQueued"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	var repo *repo_model.Repository
	if name, ok := ctx.Req.URL.Query()["repo"]; ok {
		var err error
		repo, err = repo_model.GetRepositoryByFullName(ctx, strings.TrimSpace(strings.Join(name, "")))
		if repo_model.IsErrRepoNotExist(err) {
			ctx.NotFound()
			return
		} else if err != nil {
			ctx.InternalServerError(err)
			return
		}
	}
	n, err := indexer_service.ReindexCode(ctx, repo)
	writeCodeSearchQueued(ctx, n, err)
}

// PostCodeSearchPurge drops the repositories that are deleted or trashed from the code search index
func PostCodeSearchPurge(ctx *context.APIContext) {
	// swagger:operation POST /admin/code_search/purge admin adminCodeSearchPurge
	// ---
	// summary: Drop deleted and trashed repositories that are still in the code search index
	// produces:
	// - application/json
	// responses:
	//   "202":
	//     "$ref": "#/responses/CodeSearchQueued"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	n, err := indexer_service.PurgeCodeOrphans(ctx)
	writeCodeSearchQueued(ctx, n, err)
}

func writeCodeSearchQueued(ctx *context.APIContext, n int, err error) {
	if errors.Is(err, indexer_service.ErrCodeSearchDisabled) {
		ctx.NotFound()
		return
	} else if err != nil {
		ctx.InternalServerError(err)
		return
	}
	ctx.JSON(http.StatusAccepted, &api.CodeSearchQueued{Queued: n})
}
