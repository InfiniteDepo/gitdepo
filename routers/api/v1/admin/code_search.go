// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"
	"strings"

	repo_model "forgejo.org/models/repo"
	code_indexer "forgejo.org/modules/indexer/code"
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

// ListCodeSearchIndexSets returns the index sets of the search pods with their state
func ListCodeSearchIndexSets(ctx *context.APIContext) {
	// swagger:operation GET /admin/code_search/sets admin adminListCodeSearchIndexSets
	// ---
	// summary: List the index sets of the code search pods
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/CodeSearchIndexSets"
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
	sets := make([]*api.CodeSearchIndexSet, 0, len(status.Sets))
	for _, s := range status.Sets {
		sets = append(sets, toCodeSearchIndexSet(s))
	}
	ctx.JSON(http.StatusOK, &api.CodeSearchIndexSets{Sets: sets, NoActiveSet: status.NoActiveSet})
}

// PostCodeSearchIndexSetRebuild empties an index set and indexes every repository into it
func PostCodeSearchIndexSetRebuild(ctx *context.APIContext) {
	// swagger:operation POST /admin/code_search/sets/{set}/rebuild admin adminCodeSearchIndexSetRebuild
	// ---
	// summary: Empty an index set that isn't active and index every repository into it
	// produces:
	// - application/json
	// parameters:
	// - name: set
	//   in: path
	//   description: name of the set
	//   type: string
	//   required: true
	// responses:
	//   "202":
	//     "$ref": "#/responses/CodeSearchIndexSet"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	changeCodeSearchIndexSet(ctx, "rebuild", http.StatusAccepted)
}

// PostCodeSearchIndexSetSwitch makes search answer from a complete index set
func PostCodeSearchIndexSetSwitch(ctx *context.APIContext) {
	// swagger:operation POST /admin/code_search/sets/{set}/switch admin adminCodeSearchIndexSetSwitch
	// ---
	// summary: Make code search answer from an index set, once it is complete
	// produces:
	// - application/json
	// parameters:
	// - name: set
	//   in: path
	//   description: name of the set
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/CodeSearchIndexSet"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	changeCodeSearchIndexSet(ctx, "switch", http.StatusOK)
}

// PostCodeSearchIndexSetEmpty empties an index set that isn't active
func PostCodeSearchIndexSetEmpty(ctx *context.APIContext) {
	// swagger:operation POST /admin/code_search/sets/{set}/empty admin adminCodeSearchIndexSetEmpty
	// ---
	// summary: Empty an index set that isn't active
	// produces:
	// - application/json
	// parameters:
	// - name: set
	//   in: path
	//   description: name of the set
	//   type: string
	//   required: true
	// responses:
	//   "202":
	//     "$ref": "#/responses/CodeSearchIndexSet"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	changeCodeSearchIndexSet(ctx, "empty", http.StatusAccepted)
}

// changeCodeSearchIndexSet runs the action of the admin page's set buttons and answers the set's state after it.
func changeCodeSearchIndexSet(ctx *context.APIContext, action string, status int) {
	name := ctx.Params("set")
	err := indexer_service.ChangeCodeIndexSet(ctx, name, action)
	switch {
	case errors.Is(err, indexer_service.ErrCodeSearchDisabled), errors.Is(err, code_indexer.ErrUnknownIndexSet):
		ctx.NotFound()
		return
	case errors.Is(err, code_indexer.ErrIndexSetNotReady), errors.Is(err, code_indexer.ErrIndexSetBusy):
		ctx.Error(http.StatusConflict, "", err)
		return
	case err != nil:
		ctx.InternalServerError(err)
		return
	}
	sets, err := code_indexer.IndexSets(ctx)
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	for _, s := range sets {
		if s.Name == name {
			ctx.JSON(status, toCodeSearchIndexSet(s))
			return
		}
	}
	ctx.NotFound()
}

func toCodeSearchIndexSet(s *code_indexer.IndexSetStatus) *api.CodeSearchIndexSet {
	state := s.State
	if state == repo_model.CodeIndexSetIdle {
		state = "idle"
	}
	return &api.CodeSearchIndexSet{
		Name: s.Name, State: state, Pods: s.Pods, Queueing: s.Queueing, Pending: s.Pending, Ready: s.Ready(), Busy: s.Busy(),
	}
}
