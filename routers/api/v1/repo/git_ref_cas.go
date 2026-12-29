// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	quota_model "forgejo.org/models/quota"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/branchworkflow"
	"forgejo.org/services/context"
	repo_service "forgejo.org/services/repository"
)

// UpdateGitRef creates, moves or deletes a branch or tag only while it points at an expected SHA
func UpdateGitRef(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/git/refs/{ref} repository repoUpdateGitRef
	// ---
	// summary: Create, move or delete a branch or tag only if it points at the expected SHA
	// description: The change is a push by the caller, so branch and tag protection, force-push rules (a move that
	//   is not a fast-forward is a force push) and push rules apply as for a push. An empty or zero `old_sha` creates
	//   the ref (it must not exist), an empty or zero `new_sha` deletes it. When the ref is not at `old_sha`, nothing
	//   changes and the answer is 409 with the SHA it points at now. A name that can't be used (reserved, a part
	//   starting with `-`, longer than 100 characters, taken by a branch or tag of the same name) or a symbolic ref
	//   is a 422. Deleting a tag is a plain push too, so unlike `DELETE /tags/{tag}` it is not refused for a tag that
	//   has a release, and that release becomes a draft.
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
	// - name: ref
	//   in: path
	//   description: the ref without `refs/`, e.g. `heads/main` or `tags/v1.0`
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/UpdateGitRefOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Reference"
	//   "201":
	//     "$ref": "#/responses/Reference"
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     description: The repository is a mirror, or the push was refused (protection, push rules, permissions).
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/GitRefConflict"
	//   "413":
	//     "$ref": "#/responses/quotaExceeded"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	//   "503":
	//     description: The repository's storage is being moved; retry later.

	repo := ctx.Repo().Repository
	if repo.IsMirror {
		ctx.Error(http.StatusForbidden, "", "Git Repository is a mirror.")
		return
	}
	opt := web.GetForm(ctx).(*api.UpdateGitRefOption)
	ref := "refs/" + ctx.Params("*")

	// a delete is allowed over quota and while the personal repositories are locked, as for a push
	if strings.Trim(opt.NewSHA, "0") != "" {
		context.EnforceQuotaAPI(quota_model.LimitSubjectSizeReposAll, context.QuotaTargetRepo)(ctx)
		if ctx.Written() {
			return
		}
	}

	var taskID int64
	if has, id := ctx.Authentication().ActionsTaskID().Get(); has && ctx.Doer().ID == user_model.ActionsUserID {
		taskID = id
	}

	res, err := repo_service.UpdateRefCAS(ctx, ctx.Doer(), taskID, repo, ctx.Repo().GitRepo, ref, opt.OldSHA, opt.NewSHA)
	if err != nil {
		var invalid repo_service.ErrRefInvalid
		var moved repo_service.ErrRefMoved
		switch {
		case errors.Is(err, repo_service.ErrRefNotAllowed):
			ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
		case errors.As(err, &invalid):
			ctx.Error(http.StatusUnprocessableEntity, "", invalid.Reason)
		case errors.As(err, &moved):
			ctx.JSON(http.StatusConflict, api.GitRefConflict{Message: moved.Error(), CurrentSHA: moved.Current})
		case models.IsErrTagAlreadyExists(err):
			ctx.Error(http.StatusUnprocessableEntity, "", "A tag with the same name exists.")
		case git_model.IsErrBranchNameConflict(err):
			ctx.Error(http.StatusUnprocessableEntity, "", "The branch name conflicts with an existing branch.")
		case git_model.IsErrBranchNameReserved(err):
			ctx.Error(http.StatusUnprocessableEntity, "", "The branch name is reserved.")
		default:
			if refused, ok := errors.AsType[branchworkflow.ErrBranchTypeRequired](err); ok {
				ctx.Error(http.StatusUnprocessableEntity, "", refused.Text(ctx.Locale))
			} else if status, message := pushRefusal(err); status != 0 {
				ctx.Error(status, "", message)
			} else {
				ctx.Error(http.StatusInternalServerError, "UpdateRefCAS", err)
			}
		}
		return
	}
	if res.Deleted {
		ctx.Status(http.StatusNoContent)
		return
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	ctx.JSON(status, &api.Reference{
		Ref: ref,
		URL: repo.APIURL() + "/git/" + util.PathEscapeSegments(ref),
		Object: &api.GitObject{
			SHA:  res.SHA,
			Type: res.Type,
			URL:  repo.APIURL() + "/git/" + url.PathEscape(res.Type) + "s/" + url.PathEscape(res.SHA),
		},
	})
}

// pushRefusal says how to answer a push the pre-receive hook stopped: 403 or 413 with the hook's message for a
// refusal, 0 for anything else (the hook failed, or git itself rejected the push), which is an error.
func pushRefusal(err error) (int, string) {
	line, _, _ := strings.Cut(hookMessage(err), "\n")
	msg, ok := strings.CutPrefix(line, "Forgejo: ") // what the hook's Fail writes
	msg = strings.TrimSpace(msg)
	if !ok || msg == "" {
		return 0, ""
	}
	if msg == "Quota exceeded" {
		return http.StatusRequestEntityTooLarge, msg
	}
	// what the hook says when it couldn't do its work
	for _, failure := range []string{"Internal Server", "Error checking", "Unable to ", "Protocol: ", "Rejecting changes as", "missing repository ID", "Invalid snippet limits"} {
		if strings.HasPrefix(msg, failure) {
			return 0, ""
		}
	}
	return http.StatusForbidden, msg
}
