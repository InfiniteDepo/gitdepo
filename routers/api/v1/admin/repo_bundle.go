// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"

	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
	"forgejo.org/services/repobundle"
)

// ListRepoBundles lists the backup bundles of a repository
func ListRepoBundles(ctx *context.APIContext) {
	// swagger:operation GET /admin/repo-bundles admin adminListRepoBundles
	// ---
	// summary: List the backup bundles of a repository, oldest first
	// produces:
	// - application/json
	// parameters:
	// - name: repo_id
	//   in: query
	//   description: id of the repository the bundles are of; it may be deleted
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/RepoBundleList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	bundles, err := repo_model.FindRepoBundles(ctx, ctx.FormInt64("repo_id"))
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "FindRepoBundles", err)
		return
	}
	res := make([]*api.RepoBundle, len(bundles))
	for i, b := range bundles {
		res[i] = &api.RepoBundle{
			ID: b.ID, RepoID: b.RepoID, RepoName: b.RepoName, FullID: b.FullID, DefaultBranch: b.DefaultBranch,
			Refs: b.Refs, Size: b.Size, SHA256: b.SHA256, Created: b.CreatedUnix.AsTime(), LocalGone: b.LocalGone,
			OffClusterAttempts: b.OffClusterAttempts, OffClusterError: b.OffClusterError,
		}
		if b.OffClusterUnix != 0 {
			copied := b.OffClusterUnix.AsTime()
			res[i].OffClusterCopied = &copied
		}
	}
	ctx.JSON(http.StatusOK, res)
}

// RestoreRepoBundle restores a repository from its backup bundles
func RestoreRepoBundle(ctx *context.APIContext) {
	// swagger:operation POST /admin/repo-bundles/restore admin adminRestoreRepoBundle
	// ---
	// summary: Restore the branches and tags of a repository from its backup bundles
	// description: Every bundle of the chain is checked first (checksum and git bundle verify). The target is created (private) if missing; one with branches or tags is refused unless force is set, and a mirror, an archived repository or one that is not ready is refused. A forced restore leaves the merge state of open pull requests to their next check. LFS objects, the wiki, issues and pull requests are not in the bundles.
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/RestoreRepoBundleOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Repository"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	form := web.GetForm(ctx).(*api.RestoreRepoBundleOption)
	opts := repobundle.RestoreOptions{
		SourceRepoID: form.SourceRepoID, BundleID: form.BundleID,
		OwnerName: form.Owner, RepoName: form.Name, Force: form.Force,
	}
	if form.At != nil {
		if form.BundleID != 0 {
			ctx.Error(http.StatusUnprocessableEntity, "", "use bundle_id or at, not both")
			return
		}
		opts.At = timeutil.TimeStamp(form.At.Unix())
	}
	repo, _, err := repobundle.Restore(ctx, ctx.Doer(), opts)
	switch {
	case err == nil:
		ctx.JSON(http.StatusCreated, convert.ToRepo(ctx, repo, access_model.Permission{AccessMode: perm.AccessModeOwner}))
	case errors.Is(err, repobundle.ErrNotEmpty), repo_model.IsErrRepoAlreadyExist(err):
		ctx.Error(http.StatusConflict, "", err)
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "", err)
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound(err)
	case errors.Is(err, util.ErrInvalidArgument), repobundle.IsErrCorrupt(err):
		ctx.Error(http.StatusUnprocessableEntity, "", err)
	default:
		ctx.Error(http.StatusInternalServerError, "Restore", err)
	}
}
