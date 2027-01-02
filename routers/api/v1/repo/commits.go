// Copyright 2018 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"fmt"
	"math"
	"net/http"
	"strconv"

	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
	files_service "forgejo.org/services/repository/files"
)

// GetSingleCommit get a commit via sha
func GetSingleCommit(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/git/commits/{sha} repository repoGetSingleCommit
	// ---
	// summary: Get a single commit from a repository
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
	// - name: sha
	//   in: path
	//   description: a git ref or commit sha
	//   type: string
	//   required: true
	// - name: stat
	//   in: query
	//   description: include diff stats for every commit (disable for speedup, default 'true')
	//   type: boolean
	// - name: verification
	//   in: query
	//   description: include verification for every commit (disable for speedup, default 'true')
	//   type: boolean
	// - name: files
	//   in: query
	//   description: include a list of affected files for every commit (disable for speedup, default 'true')
	//   type: boolean
	// responses:
	//   "200":
	//     "$ref": "#/responses/Commit"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "404":
	//     "$ref": "#/responses/notFound"

	sha := ctx.Params(":sha")
	if !git.IsValidRefPattern(sha) {
		ctx.Error(http.StatusUnprocessableEntity, "no valid ref or sha", fmt.Sprintf("no valid ref or sha: %s", sha))
		return
	}

	getCommit(ctx, sha, convert.ParseCommitOptions(ctx))
}

func getCommit(ctx *context.APIContext, identifier string, toCommitOpts convert.ToCommitOptions) {
	commit, err := ctx.Repo().GitRepo.GetCommit(identifier)
	if err != nil {
		if git.IsErrNotExist(err) {
			ctx.NotFound(identifier)
			return
		}
		ctx.Error(http.StatusInternalServerError, "gitRepo.GetCommit", err)
		return
	}

	json, err := convert.ToCommit(ctx, ctx.Repo().Repository, ctx.Repo().GitRepo, commit, nil, toCommitOpts)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "toCommit", err)
		return
	}
	ctx.JSON(http.StatusOK, json)
}

// GetAllCommits get all commits via
func GetAllCommits(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/commits repository repoGetAllCommits
	// ---
	// summary: Get a list of all commits from a repository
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
	// - name: sha
	//   in: query
	//   description: SHA or branch to start listing commits from (usually 'master')
	//   type: string
	// - name: path
	//   in: query
	//   description: filepath of a file/dir
	//   type: string
	// - name: follow
	//   in: query
	//   description: with path, follow the file across renames (git log --follow). The answer then has X-HasMore but no X-Total or Link header, `not` can't be used, and a page may skip at most 5000 commits (422 past that)
	//   type: boolean
	// - name: stat
	//   in: query
	//   description: include diff stats for every commit (disable for speedup, default 'true')
	//   type: boolean
	// - name: verification
	//   in: query
	//   description: include verification for every commit (disable for speedup, default 'true')
	//   type: boolean
	// - name: files
	//   in: query
	//   description: include a list of affected files for every commit (disable for speedup, default 'true')
	//   type: boolean
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// - name: not
	//   in: query
	//   description: commits that match the given specifier will not be listed.
	//   type: string
	// responses:
	//   "200":
	//     "$ref": "#/responses/CommitList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/EmptyRepository"

	if ctx.Repo().Repository.IsEmpty {
		ctx.JSON(http.StatusConflict, api.APIError{
			Message: "Git Repository is empty.",
			URL:     setting.API.SwaggerURL,
		})
		return
	}

	listOptions := utils.GetListOptions(ctx)
	if listOptions.Page <= 0 {
		listOptions.Page = 1
	}

	if listOptions.PageSize > setting.Git.CommitsRangeSize {
		listOptions.PageSize = setting.Git.CommitsRangeSize
	}

	sha := ctx.FormString("sha")
	path := ctx.FormString("path")
	not := ctx.FormString("not")

	if path != "" && ctx.FormBool("follow") {
		getFollowedCommits(ctx, sha, path, not, listOptions.Page, listOptions.PageSize)
		return
	}

	// the commits of sha and not: from the database for a repository a Git pod reads, else from the repository
	refs := [2]string{sha, not}
	if sha == "" {
		refs[0] = ctx.Repo().Repository.DefaultBranch
	}
	ids, known := commitIDsFromDatabase(ctx, refs[:])
	if !known {
		if err := ctx.Repo().OpenGitRepo(ctx); err != nil {
			ctx.ServerError("OpenGitRepo", err)
			return
		}
		gitRepo := ctx.Repo().GitRepo
		var baseCommit *git.Commit
		var err error
		switch {
		case path != "":
			if baseCommit, err = gitRepo.GetCommit(refs[0]); err != nil {
				ctx.NotFoundOrServerError("GetCommit", git.IsErrNotExist, err)
				return
			}
		case sha == "":
			head, err := gitRepo.GetHEADBranch()
			if err != nil {
				ctx.Error(http.StatusInternalServerError, "GetHEADBranch", err)
				return
			}
			if baseCommit, err = gitRepo.GetBranchCommit(head.Name); err != nil {
				ctx.Error(http.StatusInternalServerError, "GetCommit", err)
				return
			}
		default:
			if baseCommit, err = gitRepo.GetCommit(sha); err != nil {
				ctx.NotFoundOrServerError("GetCommit", git.IsErrNotExist, err)
				return
			}
		}
		ids[0] = baseCommit.ID.String()
		// a full ID goes to git as it is, as it always did: git leaves one that is no commit's out of nothing
		if ids[1] = not; not != "" && !git.ObjectFormatFromName(ctx.Repo().Repository.ObjectFormatName).IsValid(not) {
			notCommit, err := gitRepo.GetCommit(not)
			if err != nil {
				if path != "" {
					ctx.Error(http.StatusInternalServerError, "FileCommitsCount", err)
				} else {
					ctx.Error(http.StatusInternalServerError, "GetCommitsCount", err)
				}
				return
			}
			ids[1] = notCommit.ID.String()
		}
	}

	toCommitOpts := convert.ParseCommitOptions(ctx)
	list, err := files_service.CommitList(ctx, ctx.Repo().Repository, ctx.Repo().GitRepo, git.CommitListOptions{
		Commit: ids[0], Not: ids[1], Path: path, Skip: (listOptions.Page - 1) * listOptions.PageSize, Limit: listOptions.PageSize, Count: true,
		Stat: toCommitOpts.Stat, Files: toCommitOpts.Files,
	})
	if err != nil {
		ctx.NotFoundOrServerError("CommitList", git.IsErrNotExist, err) // not found: a full ID that no commit has
		return
	}
	commitsCountTotal, commits := list.Total, list.Commits()
	if path != "" && commitsCountTotal == 0 {
		ctx.NotFound("FileCommitsCount", nil)
		return
	}

	pageCount := int(math.Ceil(float64(commitsCountTotal) / float64(listOptions.PageSize)))
	userCache := make(map[string]*user_model.User)
	apiCommits := make([]*api.Commit, len(commits))

	for i := range commits {
		// Create json struct
		if apiCommits[i], err = convert.ToListedCommit(ctx, ctx.Repo().Repository, list, i, userCache, toCommitOpts.Verification); err != nil {
			ctx.Error(http.StatusInternalServerError, "toCommit", err)
			return
		}
	}

	ctx.SetLinkHeader(int(commitsCountTotal), listOptions.PageSize)
	ctx.SetTotalCountHeader(commitsCountTotal)

	// kept for backwards compatibility
	ctx.RespHeader().Set("X-Page", strconv.Itoa(listOptions.Page))
	ctx.RespHeader().Set("X-PerPage", strconv.Itoa(listOptions.PageSize))
	ctx.RespHeader().Set("X-Total", strconv.FormatInt(commitsCountTotal, 10))
	ctx.RespHeader().Set("X-PageCount", strconv.Itoa(pageCount))
	ctx.RespHeader().Set("X-HasMore", strconv.FormatBool(listOptions.Page < pageCount))
	ctx.AppendAccessControlExposeHeaders("X-Page", "X-PerPage", "X-Total", "X-PageCount", "X-HasMore")

	ctx.JSON(http.StatusOK, &apiCommits)
}

// commitIDsFromDatabase returns the commits that refs name ("" stays ""), for a request that runs without the
// repository open, and whether the database knows all of them (see git_model.RefCommitID).
func commitIDsFromDatabase(ctx *context.APIContext, refs []string) ([2]string, bool) {
	var ids [2]string
	if repo := ctx.Repo(); !repo.NoGitRepo || repo.GitRepo != nil {
		return ids, false
	}
	for i, ref := range refs {
		if ref == "" {
			continue
		}
		if ids[i], _ = git_model.RefCommitID(ctx, ctx.Repo().Repository, ref); ids[i] == "" {
			return ids, false
		}
	}
	return ids, true
}

// DownloadCommitDiffOrPatch render a commit's raw diff or patch
func DownloadCommitDiffOrPatch(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/git/commits/{sha}.{diffType} repository repoDownloadCommitDiffOrPatch
	// ---
	// summary: Get a commit's diff or patch
	// produces:
	// - text/plain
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
	// - name: sha
	//   in: path
	//   description: SHA of the commit to get
	//   type: string
	//   required: true
	// - name: diffType
	//   in: path
	//   description: whether the output is diff or patch
	//   type: string
	//   enum: [diff, patch]
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/string"
	//   "404":
	//     "$ref": "#/responses/notFound"
	sha := ctx.Params(":sha")
	diffType := git.RawDiffType(ctx.Params(":diffType"))

	op := gitpod.Op{Name: gitpod.OpRawDiff, Commit: sha, Type: string(diffType)}
	if err := gitpod.RunOp(ctx, ctx.Repo().Repository.StorageShare, ctx.Repo().Repository.StorageFolder, false, op, false, ctx.Resp, func() error {
		return git.GetRawDiff(ctx.Repo().GitRepo, sha, diffType, ctx.Resp)
	}); err != nil {
		if git.IsErrNotExist(err) {
			ctx.NotFound(sha)
			return
		}
		ctx.Error(http.StatusInternalServerError, "DownloadCommitDiffOrPatch", err)
		return
	}
}

// GetCommitPullRequest returns the pull request of the commit
func GetCommitPullRequest(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/commits/{sha}/pull repository repoGetCommitPullRequest
	// ---
	// summary: Get the pull request of the commit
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
	// - name: sha
	//   in: path
	//   description: SHA of the commit to get
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/PullRequest"
	//   "404":
	//     "$ref": "#/responses/notFound"

	pr, err := issues_model.GetPullRequestByMergedCommit(ctx, ctx.Repo().Repository.ID, ctx.Params("ref"))
	if err != nil {
		if issues_model.IsErrPullRequestNotExist(err) {
			ctx.Error(http.StatusNotFound, "GetPullRequestByMergedCommit", err)
		} else {
			ctx.Error(http.StatusInternalServerError, "GetPullRequestByIndex", err)
		}
		return
	}

	if err = pr.LoadBaseRepo(ctx); err != nil {
		ctx.Error(http.StatusInternalServerError, "LoadBaseRepo", err)
		return
	}
	if err = pr.LoadHeadRepo(ctx); err != nil {
		ctx.Error(http.StatusInternalServerError, "LoadHeadRepo", err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToAPIPullRequest(ctx, pr, ctx.Doer()))
}
