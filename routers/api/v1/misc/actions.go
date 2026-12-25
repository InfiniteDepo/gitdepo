// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package misc

import (
	"errors"
	"net/http"

	"forgejo.org/models/actions"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
)

// Retrieves a workflow run associated with a token
func GetActionsRun(ctx *context.APIContext) {
	// swagger:operation GET /actions/run miscellaneous getActionsRun
	// ---
	// summary: Get a workflow run associated with a token
	// description: >
	//   The automatic actions token must be used as the authentication mechanism
	//   (<code>Authorization: Bearer $&#x7b;&#x7b; forgejo.token &#x7d;&#x7d;</code>); other
	//   types of tokens cannot be used. The token is associated with the job, which must be still
	//   running for the request to this endpoint to succeed.
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/ActionRun"
	hasTaskID, taskID := ctx.Authentication().ActionsTaskID().Get()
	if !hasTaskID {
		ctx.Error(http.StatusForbidden, "", "must use an automatic actions token")
		return
	}
	task, err := actions.GetTaskByID(ctx, taskID)
	if err != nil {
		ctx.ServerError("GetTaskByID", err)
		return
	}
	if err := task.LoadJob(ctx); err != nil {
		ctx.ServerError("LoadJob", err)
		return
	}
	if err := task.Job.LoadRun(ctx); err != nil {
		ctx.ServerError("LoadRun", err)
		return
	}
	if err := task.Job.Run.LoadAttributes(ctx); err != nil {
		ctx.ServerError("LoadAttributes", err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToActionRun(ctx, task.Job.Run, ctx.Doer()))
}

// UploadActionsTestResults stores a test result file with the job of the token
func UploadActionsTestResults(ctx *context.APIContext) {
	// swagger:operation POST /actions/run/test_results miscellaneous uploadActionsTestResults
	// ---
	// summary: Upload a test result file (JUnit XML) for the job of a token
	// description: >
	//   The automatic actions token must be used as the authentication mechanism
	//   (<code>Authorization: Bearer $&#x7b;&#x7b; forgejo.token &#x7d;&#x7d;</code>); other
	//   types of tokens cannot be used. The results are stored with the job of the token, which must be still running,
	//   and shown in the Tests tab of its run. The request body is the file, at most 8 MiB, sent with
	//   <code>Content-Type: application/xml</code>, never <code>application/x-www-form-urlencoded</code> (a form
	//   content type is read as a form); a job may upload at most 50 files with at most 50000 test cases and
	//   50 MiB of messages, a run at most 200000 test cases and 200 MiB of messages. Not counted in quotas.
	// consumes:
	// - application/xml
	// produces:
	// - application/json
	// parameters:
	// - name: name
	//   in: query
	//   description: name of the file, shown with its results
	//   type: string
	// responses:
	//   "201":
	//     "$ref": "#/responses/ActionTestReport"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "422":
	//     "$ref": "#/responses/validationError"
	hasTaskID, taskID := ctx.Authentication().ActionsTaskID().Get()
	if !hasTaskID {
		ctx.Error(http.StatusForbidden, "", "must use an automatic actions token")
		return
	}
	task, err := actions.GetTaskByID(ctx, taskID)
	if err != nil {
		ctx.ServerError("GetTaskByID", err)
		return
	}
	report, err := actions_service.ImportTestReport(ctx, task, ctx.Req.URL.Query().Get("name"), ctx.Req.Body)
	if err != nil {
		if errors.Is(err, util.ErrInvalidArgument) {
			ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
			return
		}
		ctx.ServerError("ImportTestReport", err)
		return
	}
	ctx.JSON(http.StatusCreated, &api.ActionTestReport{
		ID: report.ID, Name: report.Name, Total: report.Total, Failed: report.Failed, Skipped: report.Skipped,
		Passed: report.Passed, Duration: report.Duration,
	})
}
