// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package misc

import (
	"errors"
	"net/http"
	"strconv"

	"forgejo.org/models/actions"
	"forgejo.org/modules/util"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/context"
	"forgejo.org/services/externalsecret"
)

// DownloadActionsSecureFile answers the content of a secure file to the job that asks with its token
func DownloadActionsSecureFile(ctx *context.APIContext) {
	// swagger:operation GET /actions/secure_files/{filename} miscellaneous downloadActionsSecureFile
	// ---
	// summary: Download a secure file of the job's repository or of its owner
	// description: >
	//   Only the automatic actions token of a running job can be used
	//   (<code>Authorization: Bearer $&#x7b;&#x7b; forgejo.token &#x7d;&#x7d;</code>). The repository's own file
	//   of that name wins over its organization's. Jobs of pull requests from forks and of reusable workflows get
	//   none, and so does a job whose <code>permissions:</code> don't grant <code>secure-files: read</code>.
	//   Downloads are recorded in the audit log (aggregated per file and job). A secret that references a key vault
	//   secret with the type <code>file</code> or <code>ssh_key</code> is downloaded by its name in the same way, if
	//   it is ticked for the job; one job gets each of them a few times at most, so keep the file.
	// produces:
	// - application/octet-stream
	// parameters:
	// - name: filename
	//   in: path
	//   description: name of the secure file
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     description: the content of the file
	//     schema:
	//       type: file
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "429":
	//     description: the job has downloaded this secret reference too often
	//   "502":
	//     description: the key vault of a secret reference could not be read
	//   "503":
	//     description: the key vault of a secret reference is busy, try again
	hasTaskID, taskID := ctx.Authentication().ActionsTaskID().Get()
	if !hasTaskID {
		ctx.Error(http.StatusForbidden, "", "must use an automatic actions token")
		return
	}
	task, err := actions.GetTaskByID(ctx, taskID)
	if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound()
		return
	} else if err != nil {
		ctx.ServerError("GetTaskByID", err)
		return
	}
	if !task.ActionsAvailable(ctx) {
		ctx.NotFound()
		return
	}
	f, content, err := actions_service.GetSecureFileForTask(ctx, task, ctx.Params("filename"))
	switch {
	case errors.Is(err, actions_service.ErrNoSecureFiles), errors.Is(err, actions_service.ErrReferenceNotReleased):
		ctx.Error(http.StatusForbidden, "", err)
		return
	case errors.Is(err, actions_service.ErrTooManyReferenceDownloads):
		ctx.Error(http.StatusTooManyRequests, "", err)
		return
	case externalsecret.Retryable(err):
		ctx.Error(http.StatusServiceUnavailable, "", err)
		return
	case externalsecret.IsError(err): // a fixed sentence, never the store's text
		ctx.Error(http.StatusBadGateway, "", err)
		return
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
		return
	case err != nil:
		ctx.ServerError("GetSecureFileForTask", err)
		return
	}
	ctx.Resp.Header().Set("Content-Type", "application/octet-stream")
	ctx.Resp.Header().Set("Content-Length", strconv.Itoa(len(content)))
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	ctx.Resp.Header().Set("X-Content-SHA256", f.SHA256)
	ctx.Resp.WriteHeader(http.StatusOK)
	_, _ = ctx.Resp.Write(content)
}
