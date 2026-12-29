// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"cmp"
	stdctx "context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"slices"

	actions_model "forgejo.org/models/actions"
	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/routers/api/v1/utils"
	codescan_service "forgejo.org/services/codescan"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
)

// MustSeeCodeScanningAlerts is the gate of the code scanning alert routes, the one of the other alerts: writers of the
// code and auditors reading; everyone else (and an Actions job token) gets 404 for a read, 403 for a write.
var MustSeeCodeScanningAlerts = mustSeeAlerts("code scanning", func(stdctx.Context, *repo_model.Repository) bool { return true })

// maxSarifBody is the largest upload request: the base64 SARIF file and a margin for the other fields.
var maxSarifBody = int64(base64.StdEncoding.EncodedLen(codescan_service.MaxCompressedBytes)) + 64<<10

// LimitSarifBody refuses an upload request larger than a SARIF file may be, before it is read.
func LimitSarifBody(ctx *context.APIContext) {
	if ctx.Req.ContentLength > maxSarifBody {
		ctx.Error(http.StatusRequestEntityTooLarge, "", "the request is too large")
		return
	}
	ctx.Req.Body = http.MaxBytesReader(ctx.Resp, ctx.Req.Body, maxSarifBody)
}

// UploadCodeScanningSarif stores the results of a code scanning tool
func UploadCodeScanningSarif(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/code-scanning/sarifs repository repoUploadCodeScanningSarif
	// ---
	// summary: Upload the results of a code scanning tool (SARIF 2.1.0)
	// description: As GitHub's API. Needs write access to the code, so an Actions job token needs the contents write
	//   permission (a job of a pull request from a fork can't upload) and uploads only for the ref of its run. The
	//   commit must be the tip of the ref or an ancestor of it. Each run of the file is an analysis of its
	//   tool, ref and category (`runAutomationDetails.id`); an analysis fixes the open alerts of the same tool, ref
	//   and category that it no longer reports. The file is processed before the answer is sent. An upload over the
	//   limits (10 MiB compressed, 16 MiB uncompressed, 20 runs, 25,000 results) is refused whole.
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
	//   schema:
	//     "$ref": "#/definitions/UploadCodeScanningSarifOption"
	// responses:
	//   "202":
	//     "$ref": "#/responses/CodeScanningSarifsReceipt"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "413":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"

	form := web.GetForm(ctx).(*api.UploadCodeScanningSarifOption)
	repo := ctx.Repo().Repository
	opts := codescan_service.UploadOptions{CommitSHA: form.CommitSHA, Ref: form.Ref, SARIF: form.Sarif, CheckoutURI: form.CheckoutURI}
	if has, taskID := ctx.Authentication().ActionsTaskID().Get(); has {
		// a job uploads only the results of its own run's ref
		task, err := actions_model.GetTaskByID(ctx, taskID)
		if err == nil {
			err = task.LoadJob(ctx)
		}
		if err == nil {
			err = task.Job.LoadRun(ctx)
		}
		if err != nil {
			ctx.Error(http.StatusInternalServerError, "GetTaskByID", err)
			return
		}
		opts.RunRef = task.Job.Run.Ref
	}
	analyses, err := codescan_service.Upload(ctx, repo, ctx.Doer(), opts)
	switch {
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
		return
	case err != nil:
		ctx.Error(http.StatusInternalServerError, "Upload", err)
		return
	}
	ctx.JSON(http.StatusAccepted, &api.CodeScanningSarifsReceipt{
		ID:  analyses[0].ID,
		URL: repo.APIURL() + "/code-scanning/alerts?ref=" + url.QueryEscape(form.Ref),
	})
}

// ListCodeScanningAlerts lists the code scanning alerts of a repository
func ListCodeScanningAlerts(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/code-scanning/alerts repository repoListCodeScanningAlerts
	// ---
	// summary: List the code scanning alerts of a repository
	// description: Newest first, of the default branch unless ref names another. Only people who can write to the code, and auditors, see them; everyone else gets 404.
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
	// - name: state
	//   in: query
	//   description: only alerts in this state on the ref (dismissed is on every ref)
	//   type: string
	//   enum: [open, fixed, dismissed]
	// - name: tool_name
	//   in: query
	//   description: only alerts of this tool
	//   type: string
	// - name: ref
	//   in: query
	//   description: only alerts an analysis of this ref reported (default the default branch)
	//   type: string
	// - name: severity
	//   in: query
	//   description: only alerts of this security severity or, for rules without one, this SARIF level
	//   type: string
	//   enum: [critical, high, medium, low, error, warning, note, none]
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/CodeScanningAlertList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"

	opts := &codescan_model.AlertSearchOptions{
		ListOptions: utils.GetListOptions(ctx),
		RepoID:      ctx.Repo().Repository.ID,
		State:       ctx.FormString("state"),
		ToolName:    ctx.FormString("tool_name"),
		Ref:         cmp.Or(ctx.FormString("ref"), git.BranchPrefix+ctx.Repo().Repository.DefaultBranch),
		Severity:    ctx.FormString("severity"),
	}
	switch {
	case opts.State != "" && !slices.Contains(codescan_model.States, opts.State):
		ctx.Error(http.StatusUnprocessableEntity, "", "unknown state")
		return
	case opts.Severity != "" && !slices.Contains(codescan_model.SecuritySeverities, opts.Severity) && !slices.Contains(codescan_model.Levels, opts.Severity):
		ctx.Error(http.StatusUnprocessableEntity, "", "unknown severity")
		return
	case len(opts.ToolName) > 128:
		ctx.Error(http.StatusUnprocessableEntity, "", "the filter is too long")
		return
	case !codescan_service.ValidRef(opts.Ref):
		ctx.Error(http.StatusUnprocessableEntity, "", "ref is not a ref name")
		return
	}
	opts.SetDefaultValues()
	alerts, total, err := db.FindAndCount[codescan_model.Alert](ctx, opts)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "FindAndCount", err)
		return
	}
	if err := codescan_model.SetRefState(ctx, alerts, opts.Ref); err != nil {
		ctx.Error(http.StatusInternalServerError, "SetRefState", err)
		return
	}
	list, err := convert.ToCodeScanningAlerts(ctx, ctx.Doer(), ctx.Repo().Repository, alerts)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "ToCodeScanningAlerts", err)
		return
	}
	ctx.SetLinkHeader(int(total), opts.PageSize)
	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, list)
}

// GetCodeScanningAlert gets a code scanning alert
func GetCodeScanningAlert(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/code-scanning/alerts/{alert_number} repository repoGetCodeScanningAlert
	// ---
	// summary: Get a code scanning alert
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
	// - name: alert_number
	//   in: path
	//   description: number of the alert
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/CodeScanningAlert"
	//   "404":
	//     "$ref": "#/responses/notFound"

	if alert := loadCodeScanningAlert(ctx); alert != nil {
		respondCodeScanningAlert(ctx, alert)
	}
}

// EditCodeScanningAlert dismisses or reopens a code scanning alert
func EditCodeScanningAlert(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/code-scanning/alerts/{alert_number} repository repoEditCodeScanningAlert
	// ---
	// summary: Dismiss or reopen a code scanning alert
	// description: State dismissed needs a dismissed_reason and takes an optional dismissed_comment of at most 280
	//   characters. State open reopens a dismissed alert (it is fixed if no analysis reports it any more); reopening
	//   an alert that is not dismissed is a 409.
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
	// - name: alert_number
	//   in: path
	//   description: number of the alert
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditCodeScanningAlertOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/CodeScanningAlert"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"

	form := web.GetForm(ctx).(*api.EditCodeScanningAlertOption)
	alert := loadCodeScanningAlert(ctx)
	if alert == nil {
		return
	}
	var err error
	switch form.State {
	case codescan_model.StateOpen:
		if form.DismissedReason != "" || form.DismissedComment != "" {
			ctx.Error(http.StatusUnprocessableEntity, "", "a reason and a comment are only for dismissing")
			return
		}
		alert, err = codescan_service.Reopen(ctx, ctx.Repo().Repository, alert.Index)
	case codescan_model.StateDismissed:
		reason, ok := convert.DismissReasonCodes[form.DismissedReason]
		if !ok {
			ctx.Error(http.StatusUnprocessableEntity, "", `dismissed_reason must be "false positive", "won't fix" or "used in tests"`)
			return
		}
		alert, err = codescan_service.Dismiss(ctx, ctx.Repo().Repository, ctx.Doer(), alert.Index, reason, form.DismissedComment)
	default:
		ctx.Error(http.StatusUnprocessableEntity, "", "state must be open or dismissed")
		return
	}
	switch {
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	case errors.Is(err, codescan_service.ErrConflict):
		ctx.Error(http.StatusConflict, "", "the alert is not dismissed")
	case err != nil:
		ctx.Error(http.StatusInternalServerError, "codescan_service", err)
	default:
		respondCodeScanningAlert(ctx, alert)
	}
}

func loadCodeScanningAlert(ctx *context.APIContext) *codescan_model.Alert {
	index := ctx.ParamsInt64("alert_number")
	if index <= 0 {
		ctx.NotFound()
		return nil
	}
	alert, err := codescan_model.GetAlert(ctx, ctx.Repo().Repository.ID, index)
	if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound()
		return nil
	}
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "GetAlert", err)
		return nil
	}
	return alert
}

func respondCodeScanningAlert(ctx *context.APIContext, alert *codescan_model.Alert) {
	list, err := convert.ToCodeScanningAlerts(ctx, ctx.Doer(), ctx.Repo().Repository, []*codescan_model.Alert{alert})
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "ToCodeScanningAlerts", err)
		return
	}
	ctx.JSON(http.StatusOK, list[0])
}
