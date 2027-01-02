// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package misc

import (
	"net/http"

	"forgejo.org/modules/markup"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/web"
	"forgejo.org/routers/common"
	"forgejo.org/services/context"
)

// Markup render markup document to HTML
func Markup(ctx *context.Context) {
	form := web.GetForm(ctx).(*api.MarkupOption)

	re := common.Renderer{
		Mode:       form.Mode,
		Text:       form.Text,
		URLPrefix:  form.Context,
		FilePath:   form.FilePath,
		BranchPath: form.BranchPath,
		IsWiki:     form.Wiki,
	}

	re.RenderMarkupWebContext(ctx, ctx.Repo)
}

// FilePreview answers with the code box of a link to lines of a file, which the "Show code" button after such a link
// asks for. Whoever may not read the code of the linked repository gets the answer of a file that doesn't exist.
func FilePreview(ctx *context.Context) {
	box, ok := markup.RenderFilePreview(ctx, ctx.FormString("link"), ctx.FormString("context"), ctx.Locale)
	if !ok {
		ctx.Status(http.StatusNotFound)
		return
	}
	ctx.Resp.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = ctx.Resp.Write([]byte(box))
}
