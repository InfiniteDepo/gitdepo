// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/modules/git"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"

	"xorm.io/builder"
)

// SearchCode searches the indexed code of a repository
func SearchCode(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/search/code repository repoSearchCode
	// ---
	// summary: Search the code of a repository
	// description: Only the default branch and the branches repo admins chose for code search are indexed.
	//   With `ref`, the search runs on that branch, tag or commit with git grep instead of the index; it
	//   finds at most 500 files and 20 lines per file, stops after 4 MiB of output or the git grep timeout, and
	//   `regex` means POSIX extended expressions. When a limit cut the search short, the answer sets the header
	//   `X-Search-Incomplete` to `true` and holds what was found until then.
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
	// - name: q
	//   in: query
	//   description: the search term, at most 256 characters
	//   type: string
	//   required: true
	// - name: branch
	//   in: query
	//   description: an indexed branch, or "all" for every indexed branch. Default is the default branch.
	//   type: string
	// - name: ref
	//   in: query
	//   description: a branch, tag or commit ID to search exactly with git grep, indexed or not. Not with `branch`.
	//   type: string
	// - name: mode
	//   in: query
	//   description: how to match the term. "fuzzy" needs fuzzy search to be enabled and no `ref`, "regex" a code indexer that supports it or a `ref`.
	//   type: string
	//   enum: [exact, union, fuzzy, regex]
	//   default: exact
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
	//     "$ref": "#/responses/CodeSearchResults"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "503":
	//     description: the code indexer is not available, or code search is busy

	keyword := strings.TrimSpace(ctx.FormString("q"))
	if ctx.FormString("ref") != "" {
		grepSearchCode(ctx, keyword)
		return
	}

	if !setting.Indexer.RepoIndexerEnabled {
		ctx.Error(http.StatusServiceUnavailable, "", "code search is not enabled")
		return
	}

	if keyword == "" {
		ctx.Error(http.StatusUnprocessableEntity, "", "q is required")
		return
	}

	mode, ok := indexerSearchMode(ctx)
	if !ok {
		return
	}

	repo := ctx.Repo().Repository
	branch := ctx.FormString("branch")
	allBranches := branch == "all"
	if branch == repo.DefaultBranch {
		branch = ""
	}
	if branch != "" && !allBranches {
		branches, err := code_indexer.IndexedBranchNames(ctx, repo)
		if err != nil {
			ctx.InternalServerError(err)
			return
		}
		if !slices.Contains(branches, branch) {
			ctx.Error(http.StatusUnprocessableEntity, "", "branch is not indexed")
			return
		}
	}

	listOptions := utils.GetListOptions(ctx)
	total, results, _, err := code_indexer.PerformSearch(ctx, &code_indexer.SearchOptions{
		RepoIDs:     []int64{repo.ID},
		Keyword:     keyword,
		Mode:        mode,
		Branch:      branch,
		AllBranches: allBranches,
		Paginator:   &listOptions,
	})
	if errors.Is(err, code_indexer.ErrInvalidQuery) {
		ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
		return
	} else if errors.Is(err, code_indexer.ErrSearchBusy) {
		ctx.Resp.Header().Set("Retry-After", "5")
		ctx.Error(http.StatusServiceUnavailable, "", err.Error())
		return
	} else if err != nil {
		if !code_indexer.IsAvailable(ctx) {
			ctx.Error(http.StatusServiceUnavailable, "", "the code indexer is not available")
			return
		}
		ctx.InternalServerError(err)
		return
	}

	apiResults := make([]api.CodeSearchResult, 0, len(results))
	for _, r := range results {
		if r.Branch == "" || r.Branch == "HEAD" {
			r.Branch = repo.DefaultBranch
		}
		lines := make([]int, 0, len(r.Lines))
		for _, l := range r.Lines {
			lines = append(lines, l.Num)
		}
		apiResults = append(apiResults, api.CodeSearchResult{
			Filename:    r.Filename,
			Branch:      r.Branch,
			CommitID:    r.CommitID,
			Language:    r.Language,
			LineNumbers: lines,
		})
	}

	ctx.SetTotalCountHeader(int64(total))
	ctx.SetLinkHeader(total, listOptions.PageSize)
	ctx.JSON(http.StatusOK, apiResults)
}

// indexerSearchMode reads the mode of an indexer search; false when it answered the request.
func indexerSearchMode(ctx *context.APIContext) (code_indexer.SearchMode, bool) {
	switch m := ctx.FormString("mode"); m {
	case "", "exact":
		return code_indexer.SearchModeExact, true
	case "union":
		return code_indexer.SearchModeUnion, true
	case "fuzzy":
		if !setting.Indexer.RepoIndexerEnableFuzzy {
			ctx.Error(http.StatusUnprocessableEntity, "", "fuzzy search is not enabled")
			return 0, false
		}
		return code_indexer.SearchModeFuzzy, true
	case "regex":
		if !code_indexer.SupportsRegex() {
			ctx.Error(http.StatusUnprocessableEntity, "", "regex search is not supported by the code indexer")
			return 0, false
		}
		return code_indexer.SearchModeRegex, true
	default:
		ctx.Error(http.StatusUnprocessableEntity, "", "unknown mode "+m)
		return 0, false
	}
}

// SearchCodeAll searches the indexed code of every repository the caller can read
func SearchCodeAll(ctx *context.APIContext) {
	// swagger:operation GET /search/code repository searchCode
	// ---
	// summary: Search the code of every repository the caller can read
	// description: Searches the default branch of each repository in the code index. Repositories the caller
	//   (or the token's repository restriction) can't read are left out, also from the total count.
	//   Repository, project, organization and job tokens get 403, as they search one repository at a time.
	// produces:
	// - application/json
	// parameters:
	// - name: q
	//   in: query
	//   description: the search term, at most 256 characters
	//   type: string
	//   required: true
	// - name: mode
	//   in: query
	//   description: how to match the term. "fuzzy" needs fuzzy search to be enabled, "regex" a code indexer that supports it.
	//   type: string
	//   enum: [exact, union, fuzzy, regex]
	//   default: exact
	// - name: language
	//   in: query
	//   description: only files of this language
	//   type: string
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
	//     "$ref": "#/responses/CodeSearchResults"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "503":
	//     description: the code indexer is not available

	if !setting.Indexer.RepoIndexerEnabled {
		ctx.Error(http.StatusServiceUnavailable, "", "code search is not enabled")
		return
	}
	keyword := strings.TrimSpace(ctx.FormString("q"))
	if keyword == "" {
		ctx.Error(http.StatusUnprocessableEntity, "", "q is required")
		return
	}
	mode, ok := indexerSearchMode(ctx)
	if !ok {
		return
	}

	if doer := ctx.Doer(); doer != nil && doer.ID < 0 {
		// repository, project and organization tokens and job tokens reach repositories outside the rules of
		// AccessibleRepositoryCondition; they search one repository at a time
		ctx.Error(http.StatusForbidden, "", "this token can only search one repository at a time")
		return
	}

	// computed before the query: reading a dynamic setting while a session is being built breaks it
	unitAvailable := repo_model.AvailableUnitTypeCond(ctx, "`repository`.owner_id", unit.TypeCode)
	// the total must count only repositories whose code the caller can read, so filter here, not after the search
	cond := repo_model.AccessibleRepositoryCondition(ctx.Doer(), unit.TypeCode).
		And(builder.Eq{"`repository`.trashed_unix": 0},
			builder.In("`repository`.id", builder.Select("repo_id").From("repo_unit").Where(builder.Eq{"type": unit.TypeCode})),
			unitAvailable,
			ctx.Reducer().RepoReadAccessFilter())
	if ctx.PublicOnly() {
		cond = cond.And(builder.Eq{"is_private": false})
	}
	repoIDs, err := repo_model.SearchRepositoryIDsByCondition(ctx, cond)
	if err != nil {
		ctx.InternalServerError(err)
		return
	}

	listOptions := utils.GetListOptions(ctx)
	apiResults := []api.CodeSearchResult{}
	total := 0
	if len(repoIDs) > 0 {
		var results code_indexer.Results
		total, results, _, err = code_indexer.PerformSearch(ctx, &code_indexer.SearchOptions{
			RepoIDs:   repoIDs,
			Keyword:   keyword,
			Mode:      mode,
			Language:  ctx.FormString("language"),
			Paginator: &listOptions,
		})
		if errors.Is(err, code_indexer.ErrInvalidQuery) {
			ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
			return
		} else if err != nil {
			if !code_indexer.IsAvailable(ctx) {
				ctx.Error(http.StatusServiceUnavailable, "", "the code indexer is not available")
				return
			}
			ctx.InternalServerError(err)
			return
		}

		repos, err := repo_model.GetRepositoriesMapByIDs(ctx, results.RepoIDs())
		if err != nil {
			ctx.InternalServerError(err)
			return
		}
		readable := make(map[int64]bool, len(repos))
		for id, repo := range repos {
			perm, err := access_model.GetUserRepoPermissionWithReducer(ctx, repo, ctx.Doer(), ctx.Reducer())
			if err != nil {
				ctx.InternalServerError(err)
				return
			}
			readable[id] = perm.CanRead(unit.TypeCode)
		}
		for _, r := range results {
			if !readable[r.RepoID] {
				continue // the index is behind the database: the repository went away or the caller lost access
			}
			repo := repos[r.RepoID]
			if r.Branch == "" || r.Branch == "HEAD" {
				r.Branch = repo.DefaultBranch
			}
			lines := make([]int, 0, len(r.Lines))
			for _, l := range r.Lines {
				lines = append(lines, l.Num)
			}
			apiResults = append(apiResults, api.CodeSearchResult{
				Repository:  repo.FullName(),
				Filename:    r.Filename,
				Branch:      r.Branch,
				CommitID:    r.CommitID,
				Language:    r.Language,
				LineNumbers: lines,
			})
		}
	}

	ctx.SetTotalCountHeader(int64(total))
	ctx.SetLinkHeader(total, listOptions.PageSize)
	ctx.JSON(http.StatusOK, apiResults)
}

// GrepMaxFiles is the most files a search at a ref finds (a variable for tests).
var GrepMaxFiles = 500

// grepSearchCode searches the repository at the ref of the request with git grep.
func grepSearchCode(ctx *context.APIContext, keyword string) {
	if keyword == "" {
		ctx.Error(http.StatusUnprocessableEntity, "", "q is required")
		return
	}
	if len(keyword) > 256 { // the indexer's limit
		ctx.Error(http.StatusUnprocessableEntity, "", "q is too long")
		return
	}
	if ctx.FormString("branch") != "" {
		ctx.Error(http.StatusUnprocessableEntity, "", "ref and branch can't be used together")
		return
	}
	var mode git.GrepMode
	switch m := ctx.FormString("mode"); m {
	case "", "exact":
		mode = git.FixedGrepMode
	case "union":
		mode = git.FixedAnyGrepMode
	case "regex":
		mode = git.RegExpGrepMode
	default:
		ctx.Error(http.StatusUnprocessableEntity, "", "mode "+m+" can't be used with ref")
		return
	}

	commit, err := git.GrepRefCommit(ctx.Repo().GitRepo, ctx.FormString("ref"))
	if git.IsErrNotExist(err) {
		ctx.NotFound()
		return
	} else if err != nil {
		ctx.InternalServerError(err)
		return
	}

	res, incomplete, err := git.GrepSearchLimited(ctx, ctx.Repo().GitRepo, keyword, git.GrepOptions{
		RefName:        commit.ID.String(),
		MaxResultLimit: GrepMaxFiles,
		Mode:           mode,
	})
	if err != nil {
		if mode == git.RegExpGrepMode && git.IsErrorExitCode(err, 128) {
			ctx.Error(http.StatusUnprocessableEntity, "", "invalid regular expression")
			return
		}
		ctx.InternalServerError(err)
		return
	}

	listOptions := utils.GetListOptions(ctx)
	skip, take := listOptions.GetSkipTake()
	start := min(skip, len(res))
	end := min(start+take, len(res))
	apiResults := make([]api.CodeSearchResult, 0, end-start)
	for _, r := range res[start:end] {
		apiResults = append(apiResults, api.CodeSearchResult{
			Filename:    r.Filename,
			CommitID:    commit.ID.String(),
			LineNumbers: r.LineNumbers,
			Lines:       r.LineCodes,
		})
	}

	if incomplete {
		ctx.RespHeader().Set("X-Search-Incomplete", "true")
		ctx.AppendAccessControlExposeHeaders("X-Search-Incomplete")
	}
	ctx.SetTotalCountHeader(int64(len(res)))
	ctx.SetLinkHeader(len(res), listOptions.PageSize)
	ctx.JSON(http.StatusOK, apiResults)
}
