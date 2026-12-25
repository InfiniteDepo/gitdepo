// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"html"
	"net/http"
	"strings"

	"forgejo.org/modules/base"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/routers/common"
	ai_service "forgejo.org/services/ai"
	"forgejo.org/services/context"
)

const tplAI base.TplName = "admin/ai"

// aiProviderView is a provider as shown: never its key.
type aiProviderView struct {
	Role, Type, BaseURL, Model string
	HasKey                     bool
}

// aiAdmin is checked by every handler on top of the admin route group: this decides where code is sent.
func aiAdmin(ctx *context.Context) bool {
	if !common.IsMaintenanceAdmin(ctx.Doer) {
		ctx.Error(http.StatusForbidden, "site administrators only")
		return false
	}
	return true
}

// AI shows the AI settings
func AI(ctx *context.Context) {
	if !aiAdmin(ctx) {
		return
	}
	s := ai_service.LoadFresh(ctx)
	ctx.Data["Title"] = ctx.Tr("admin.ai")
	ctx.Data["PageIsAdminAI"] = true
	ctx.Data["Enabled"] = s.Enabled
	ctx.Data["RetentionAcknowledged"] = s.RetentionAcknowledged
	ctx.Data["PlainHTTPHosts"] = strings.Join(s.PlainHTTPHosts, "\n")
	ctx.Data["ProviderTypes"] = setting.AIProviderTypes()
	ctx.Data["Providers"] = []aiProviderView{
		{ai_service.RoleChat, s.Chat.Type, s.Chat.BaseURL, s.Chat.Model, s.Chat.KeyEnc != ""},
		{ai_service.RoleEmbedding, s.Embedding.Type, s.Embedding.BaseURL, s.Embedding.Model, s.Embedding.KeyEnc != ""},
	}
	ctx.HTML(http.StatusOK, tplAI)
}

func aiError(ctx *context.Context, err error) {
	switch {
	case errors.Is(err, util.ErrInvalidArgument), errors.Is(err, ai_service.ErrTestRateLimited), errors.Is(err, ai_service.ErrBusy),
		errors.Is(err, ai_service.ErrNoProvider):
		// the flash renders HTML and the message can carry what the admin typed
		ctx.Flash.Error(html.EscapeString(err.Error()))
		ctx.Redirect(setting.AppSubURL + "/admin/ai")
	default:
		ctx.ServerError("AI", err)
	}
}

func aiProviderInput(ctx *context.Context, role string) ai_service.ProviderInput {
	str := func(key string) *string { s := ctx.FormString(role + "_" + key); return &s }
	in := ai_service.ProviderInput{Type: str("type"), BaseURL: str("base_url"), Model: str("model"), ClearKey: ctx.FormBool(role + "_clear_key")}
	if k := ctx.FormString(role + "_key"); k != "" {
		in.Key = &k
	}
	return in
}

// AIPost saves the AI settings
func AIPost(ctx *context.Context) {
	if !aiAdmin(ctx) {
		return
	}
	enabled := ctx.FormBool("enabled")
	hosts := strings.Fields(ctx.FormString("plain_http_hosts"))
	// the box is never shown ticked, so a tick is always the admin's: without one the stored acknowledgement is
	// kept, and Save clears it when a provider changes
	var ack *bool
	if ctx.FormBool("retention_acknowledged") {
		ack = new(true)
	}
	if _, err := ai_service.Save(ctx, ai_service.Input{
		Enabled: &enabled, RetentionAcknowledged: ack, PlainHTTPHosts: &hosts,
		Chat: aiProviderInput(ctx, ai_service.RoleChat), Embedding: aiProviderInput(ctx, ai_service.RoleEmbedding),
	}); err != nil {
		aiError(ctx, err)
		return
	}
	ctx.Flash.Success(ctx.Tr("admin.ai.saved"))
	ctx.Redirect(setting.AppSubURL + "/admin/ai")
}

// AITest sends the fixed test request to a saved provider
func AITest(ctx *context.Context) {
	if !aiAdmin(ctx) {
		return
	}
	role := ctx.Params("role")
	if role != ai_service.RoleChat && role != ai_service.RoleEmbedding {
		ctx.NotFound("AITest", nil)
		return
	}
	ctx.Req.Body = http.MaxBytesReader(ctx.Resp, ctx.Req.Body, 1024) // the test takes no input
	res, err := ai_service.Test(ctx, ctx.Doer.ID, role)
	if err != nil {
		aiError(ctx, err) // anything but the known refusals is a 500: its text can name internal hosts
		return
	}
	if res.Error != "" {
		ctx.Flash.Error(ctx.Tr("admin.ai.test_failed", res.Error))
	} else {
		ctx.Flash.Success(ctx.Tr("admin.ai.test_ok", res.Status))
	}
	ctx.Redirect(setting.AppSubURL + "/admin/ai")
}
