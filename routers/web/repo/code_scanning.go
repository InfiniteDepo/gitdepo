// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/base"
	"forgejo.org/modules/git"
	"forgejo.org/modules/util"
	codescan_service "forgejo.org/services/codescan"
	"forgejo.org/services/context"
	vulnerability_service "forgejo.org/services/vulnerability"
)

const (
	tplCodeScanningAlerts base.TplName = "repo/security/code_scanning"
	tplCodeScanningAlert  base.TplName = "repo/security/code_scanning_alert"
)

// MustSeeCodeScanning is the gate of the code scanning pages: the viewers of the other alerts (writers of the code,
// admins, auditors reading), once something was uploaded (setSecurityTab decides both). Everyone else gets a 404.
func MustSeeCodeScanning(ctx *context.Context) {
	if !vulnerability_service.CanSeeAlerts(&ctx.Repo.Permission, ctx.IsAlertAuditorView()) || ctx.Data["ShowCodeScanning"] != true {
		ctx.NotFound("MustSeeCodeScanning", nil)
		return
	}
	ctx.Data["PageIsSecurity"], ctx.Data["PageIsCodeScanning"] = true, true
	ctx.Data["CanDismissAlerts"] = vulnerability_service.CanDismissAlerts(&ctx.Repo.Permission) && !ctx.Repo.Repository.IsArchived
	ctx.Data["DismissReasons"] = codescan_model.DismissReasons
	ctx.Data["MaxCommentRunes"] = codescan_model.MaxCommentRunes
}

// codeScanningRow is an alert as the pages show it.
type codeScanningRow struct {
	*codescan_model.Alert
	Title       string
	DismissedBy *user_model.User
}

func buildCodeScanningRows(ctx *context.Context, alerts []*codescan_model.Alert) ([]*codeScanningRow, error) {
	var userIDs []int64
	for _, a := range alerts {
		if a.DismissedByID != 0 {
			userIDs = append(userIDs, a.DismissedByID)
		}
	}
	users, err := user_model.GetUsersByIDsWithBots(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	rows := make([]*codeScanningRow, 0, len(alerts))
	for _, a := range alerts {
		r := &codeScanningRow{Alert: a, Title: a.RuleDescription}
		if r.Title == "" {
			r.Title = a.RuleName
		}
		if r.Title == "" {
			r.Title = a.RuleID
		}
		r.Title, _, _ = strings.Cut(r.Title, "\n")
		if a.DismissedByID != 0 {
			_, r.DismissedBy = user_model.GetUserFromMap(a.DismissedByID, users)
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// CodeScanningAlerts lists the code scanning alerts of the repository.
func CodeScanningAlerts(ctx *context.Context) {
	repo := ctx.Repo.Repository
	ctx.Data["Title"] = ctx.Tr("repo.code_scanning.title")
	tools, err := codescan_model.Tools(ctx, repo.ID)
	if err != nil {
		ctx.ServerError("Tools", err)
		return
	}
	refs, err := codescan_model.Refs(ctx, repo.ID)
	if err != nil {
		ctx.ServerError("Refs", err)
		return
	}
	// the default branch's alerts unless another ref is chosen, as the counts of the Security tab
	defaultRef := git.BranchPrefix + repo.DefaultBranch
	ref := ctx.FormString("ref") // any ref, also one past the 100 refs of the filter
	if !codescan_service.ValidRef(ref) || !strings.HasPrefix(ref, "refs/") {
		ref = defaultRef
	}
	for _, r := range []string{defaultRef, ref} {
		if !slices.Contains(refs, r) {
			refs = append([]string{r}, refs...)
		}
	}
	state := formChoice(ctx, "state", codescan_model.States)
	if state == "" {
		state = codescan_model.StateOpen
	}
	opts := &codescan_model.AlertSearchOptions{
		ListOptions: db.ListOptions{Page: max(ctx.FormInt("page"), 1), PageSize: alertPageSize},
		RepoID:      repo.ID,
		Ref:         ref,
		State:       state,
		ToolName:    formChoice(ctx, "tool", tools),
		Severity:    formChoice(ctx, "severity", append(slices.Clone(codescan_model.SecuritySeverities), codescan_model.Levels...)),
	}
	alerts, total, err := db.FindAndCount[codescan_model.Alert](ctx, opts)
	if err != nil {
		ctx.ServerError("FindAndCount", err)
		return
	}
	if err := codescan_model.SetRefState(ctx, alerts, ref); err != nil {
		ctx.ServerError("SetRefState", err)
		return
	}
	rows, err := buildCodeScanningRows(ctx, alerts)
	if err != nil {
		ctx.ServerError("buildCodeScanningRows", err)
		return
	}
	ctx.Data["Alerts"] = rows
	ctx.Data["State"], ctx.Data["Tool"], ctx.Data["Severity"] = state, opts.ToolName, opts.Severity
	ctx.Data["Tools"], ctx.Data["Refs"], ctx.Data["Ref"] = tools, refs, ref
	if ref != defaultRef {
		ctx.Data["RefQuery"] = "ref=" + url.QueryEscape(ref)
	}
	ctx.Data["HasFilter"] = opts.ToolName != "" || opts.Severity != "" || ref != defaultRef
	counts, err := codescan_model.CountAlertsByState(ctx, repo.ID, ref)
	if err != nil {
		ctx.ServerError("CountAlertsByState", err)
		return
	}
	tabCounts := make(map[string]int64, len(codescan_model.States))
	for _, s := range codescan_model.States {
		tabCounts[s] = counts[s]
	}
	ctx.Data["Counts"] = tabCounts
	pager := context.NewPagination(int(total), alertPageSize, opts.Page, 5)
	for k, v := range map[string]string{"state": state, "tool": opts.ToolName, "severity": opts.Severity, "ref": ref} {
		if v != "" && (k != "ref" || v != defaultRef) {
			pager.AddParamString(k, v)
		}
	}
	ctx.Data["Page"] = pager
	ctx.HTML(http.StatusOK, tplCodeScanningAlerts)
}

func loadCodeScanningAlertForPage(ctx *context.Context) *codescan_model.Alert {
	alert, err := codescan_model.GetAlert(ctx, ctx.Repo.Repository.ID, ctx.ParamsInt64(":index"))
	if err != nil {
		if errors.Is(err, codescan_model.ErrAlertNotExist) {
			ctx.NotFound("GetAlert", err)
		} else {
			ctx.ServerError("GetAlert", err)
		}
		return nil
	}
	return alert
}

// CodeScanningAlert shows one alert with the analyses that reported it.
func CodeScanningAlert(ctx *context.Context) {
	alert := loadCodeScanningAlertForPage(ctx)
	if alert == nil {
		return
	}
	rows, err := buildCodeScanningRows(ctx, []*codescan_model.Alert{alert})
	if err != nil {
		ctx.ServerError("buildCodeScanningRows", err)
		return
	}
	instances, err := codescan_model.GetInstances(ctx, alert.ID)
	if err != nil {
		ctx.ServerError("GetInstances", err)
		return
	}
	ctx.Data["Title"] = rows[0].Title
	ctx.Data["Alert"] = rows[0]
	ctx.Data["Instances"] = instances
	ctx.HTML(http.StatusOK, tplCodeScanningAlert)
}

func codeScanningRedirect(ctx *context.Context, err error, done string) {
	switch {
	case err == nil:
		ctx.Flash.Success(ctx.Tr(done))
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound("alert", err)
		return
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Flash.Error(ctx.Tr("repo.security.alert.invalid"))
	case errors.Is(err, codescan_service.ErrConflict):
		ctx.Flash.Error(ctx.Tr("repo.security.alert.conflict"))
	default:
		ctx.ServerError("alert", err)
		return
	}
	ctx.Redirect(ctx.Repo.RepoLink + "/security/code-scanning/" + strconv.FormatInt(ctx.ParamsInt64(":index"), 10))
}

// CodeScanningAlertDismiss dismisses an alert with a reason and an optional comment.
func CodeScanningAlertDismiss(ctx *context.Context) {
	if !mustWriteAlerts(ctx) || loadCodeScanningAlertForPage(ctx) == nil {
		return
	}
	_, err := codescan_service.Dismiss(ctx, ctx.Repo.Repository, ctx.Doer, ctx.ParamsInt64(":index"), strings.TrimSpace(ctx.FormString("reason")), ctx.FormString("comment"))
	codeScanningRedirect(ctx, err, "repo.security.alert.dismissed_done")
}

// CodeScanningAlertReopen reopens a dismissed alert.
func CodeScanningAlertReopen(ctx *context.Context) {
	if !mustWriteAlerts(ctx) || loadCodeScanningAlertForPage(ctx) == nil {
		return
	}
	_, err := codescan_service.Reopen(ctx, ctx.Repo.Repository, ctx.ParamsInt64(":index"))
	codeScanningRedirect(ctx, err, "repo.security.alert.reopened_done")
}
