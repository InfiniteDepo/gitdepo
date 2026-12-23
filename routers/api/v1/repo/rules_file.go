// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"net/http"

	git_model "forgejo.org/models/git"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/web"
	"forgejo.org/services/context"
)

// ValidateRulesFile checks a rules file
func ValidateRulesFile(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/rules-file/validate repository repoValidateRulesFile
	// ---
	// summary: Check a rules file (.gitdepo/rules.yaml), given or read from a branch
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
	//     "$ref": "#/definitions/RulesFileValidateOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/RulesFileValidation"
	//   "404":
	//     "$ref": "#/responses/notFound"

	opt := web.GetForm(ctx).(*api.RulesFileValidateOption)
	res := &api.RulesFileValidation{Errors: []string{}}
	if opt.Content != "" {
		res.Found = true
		if _, problems := git_model.ParseRulesFile([]byte(opt.Content)); problems != nil {
			res.Errors = problems
		}
	} else {
		repo := ctx.Repo().Repository
		ref := opt.Ref
		if ref == "" {
			ref = repo.DefaultBranch
		}
		branch, err := git_model.GetBranch(ctx, repo.ID, ref)
		if git_model.IsErrBranchNotExist(err) || err == nil && branch.IsDeleted {
			ctx.NotFound()
			return
		} else if err != nil {
			ctx.Error(http.StatusInternalServerError, "GetBranch", err)
			return
		}
		_, problems, from, err := git_model.ReadRulesFile(ctx, repo, ref)
		if err != nil {
			ctx.Error(http.StatusInternalServerError, "ReadRulesFile", err)
			return
		}
		res.Found, res.Branch = from != "", from
		if problems != nil {
			res.Errors = problems
		}
	}
	res.Valid = res.Found && len(res.Errors) == 0
	ctx.JSON(http.StatusOK, res)
}
