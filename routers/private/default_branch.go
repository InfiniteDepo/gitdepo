// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"context"
	"fmt"
	"net/http"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/private"
	app_context "forgejo.org/services/context"
)

// SetDefaultBranch updates the default branch
func SetDefaultBranch(ctx *app_context.PrivateContext) {
	branch := ctx.Params(":branch")

	changed := ctx.Repo.Repository.DefaultBranch != branch
	ctx.Repo.Repository.DefaultBranch = branch
	if err := gitrepo.SetDefaultBranch(ctx, ctx.Repo.Repository, ctx.Repo.Repository.DefaultBranch); err != nil {
		ctx.JSON(http.StatusInternalServerError, private.Response{
			Err: fmt.Sprintf("Unable to set default branch on repository: %s Error: %v", ctx.Repo.Repository.FullName(), err),
		})
		return
	}

	repo := ctx.Repo.Repository
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.UpdateDefaultBranch(ctx, repo); err != nil || !changed {
			return err
		}
		return git_model.FollowDefaultBranch(ctx, repo)
	}); err != nil {
		ctx.JSON(http.StatusInternalServerError, private.Response{
			Err: fmt.Sprintf("Unable to set default branch on repository: %s Error: %v", ctx.Repo.Repository.FullName(), err),
		})
		return
	}
	ctx.PlainText(http.StatusOK, "success")
}
