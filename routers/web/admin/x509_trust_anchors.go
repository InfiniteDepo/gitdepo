// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"

	asymkey_model "forgejo.org/models/asymkey"
	"forgejo.org/modules/base"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
)

const (
	tplX509TrustAnchors base.TplName = "admin/x509_trust_anchors"

	x509TrustAnchorsLink = "/admin/signing/x509"
)

// X509TrustAnchors lists the CA certificates X.509 commit and tag signatures may chain to.
func X509TrustAnchors(ctx *context.Context) {
	anchors, err := asymkey_model.FindX509TrustAnchors(ctx, 0)
	if err != nil {
		ctx.ServerError("FindX509TrustAnchors", err)
		return
	}
	ctx.Data["Title"] = ctx.Tr("admin.x509")
	ctx.Data["PageIsAdminX509"] = true
	ctx.Data["Anchors"] = anchors
	ctx.HTML(http.StatusOK, tplX509TrustAnchors)
}

// X509TrustAnchorAdd adds a CA certificate to the site's trust store.
func X509TrustAnchorAdd(ctx *context.Context) {
	_, err := asymkey_model.AddX509TrustAnchor(ctx, 0, ctx.FormString("certificate"))
	switch {
	case err == nil:
		ctx.Flash.Success(ctx.Tr("admin.x509.added"))
	case errors.Is(err, util.ErrInvalidArgument), errors.Is(err, util.ErrAlreadyExist):
		ctx.Flash.Error(ctx.Tr("admin.x509.invalid", err.Error()))
	default:
		ctx.ServerError("AddX509TrustAnchor", err)
		return
	}
	ctx.Redirect(setting.AppSubURL + x509TrustAnchorsLink)
}

// X509TrustAnchorDelete removes a CA certificate from the site's trust store.
func X509TrustAnchorDelete(ctx *context.Context) {
	err := asymkey_model.DeleteX509TrustAnchor(ctx, 0, ctx.ParamsInt64("id"))
	switch {
	case err == nil:
		ctx.Flash.Success(ctx.Tr("admin.x509.deleted"))
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound("DeleteX509TrustAnchor", err)
		return
	default:
		ctx.ServerError("DeleteX509TrustAnchor", err)
		return
	}
	ctx.Redirect(setting.AppSubURL + x509TrustAnchorsLink)
}
