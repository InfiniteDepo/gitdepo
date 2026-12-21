// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/modules/git"
	"forgejo.org/modules/optional"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/services/context"

	"xorm.io/builder"
)

// Ref is Bitbucket's RestBranch and RestTag. A branch carries `isDefault`, the name Bitbucket sends and its clients
// read (the OpenAPI description calls it `default`).
type Ref struct {
	ID              string  `json:"id"`
	DisplayID       string  `json:"displayId"`
	Type            string  `json:"type"`
	LatestCommit    string  `json:"latestCommit,omitempty"`
	LatestChangeset string  `json:"latestChangeset,omitempty"`
	IsDefault       *bool   `json:"isDefault,omitempty"`
	Hash            *string `json:"hash,omitempty"`
}

func toBranch(name, commitID, defaultBranch string) *Ref {
	isDefault := name == defaultBranch
	return &Ref{
		ID:              git.BranchPrefix + name,
		DisplayID:       name,
		Type:            "BRANCH",
		LatestCommit:    commitID,
		LatestChangeset: commitID,
		IsDefault:       &isDefault,
	}
}

// hasControl reports a control character, which would end a line of git's batch input early.
func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// ListBranches lists the branches, by name (orderBy ALPHABETICAL, the default) or newest commit first
// (MODIFICATION); filterText narrows them by name.
func ListBranches(ctx *context.APIContext) {
	start, limit := pageParams(ctx)
	repo := ctx.Repo().Repository
	if repo.IsEmpty {
		ctx.JSON(http.StatusOK, newPage([]*Ref{}, start, limit))
		return
	}
	opts := git_model.FindBranchOptions{
		RepoID:          repo.ID,
		IsDeletedBranch: optional.Some(false),
		OrderBy:         "name ASC",
	}
	filter := strings.ToLower(ctx.FormTrim("filterText"))
	if filter != "" {
		// case-insensitive on every database, as for tags
		opts.Cond = builder.Expr("LOWER(name) LIKE ?", "%"+filter+"%")
	}
	if strings.EqualFold(ctx.FormString("orderBy"), "MODIFICATION") {
		opts.OrderBy = "commit_time DESC, name ASC"
	}
	find := func() ([]*git_model.Branch, error) {
		branches := make([]*git_model.Branch, 0, limit+1)
		return branches, db.GetEngine(ctx).Where(opts.ToConds()).OrderBy(opts.ToOrders()).Limit(limit+1, start).Find(&branches)
	}
	branches, err := find()
	if err == nil && len(branches) == 0 && start == 0 && filter == "" {
		// a non-empty repository has a branch: sync them, as the native API does
		if _, err = repo_module.SyncRepoBranches(ctx, repo.ID, 0); err == nil {
			branches, err = find()
		}
	}
	if err != nil {
		serverError(ctx, "ListBranches", err)
		return
	}
	refs := make([]*Ref, 0, len(branches))
	for _, b := range branches {
		refs = append(refs, toBranch(b.Name, b.CommitID, repo.DefaultBranch))
	}
	ctx.JSON(http.StatusOK, newPage(refs, start, limit))
}

// GetDefaultBranch answers the default branch if it exists, 204 for an empty repository.
func GetDefaultBranch(ctx *context.APIContext) {
	repo := ctx.Repo().Repository
	if repo.IsEmpty {
		ctx.Status(http.StatusNoContent)
		return
	}
	commitID, err := ctx.Repo().GitRepo.GetBranchCommitID(repo.DefaultBranch)
	if git.IsErrNotExist(err) || repo.DefaultBranch == "" {
		writeNotFound(ctx, exNoSuchBranch, fmt.Sprintf("Repository %s has no default branch.", repo.LowerName))
		return
	} else if err != nil {
		serverError(ctx, "GetBranchCommitID", err)
		return
	}
	ctx.JSON(http.StatusOK, toBranch(repo.DefaultBranch, commitID, repo.DefaultBranch))
}

// GetConfiguredDefaultBranch answers the configured default branch, which may not exist yet.
func GetConfiguredDefaultBranch(ctx *context.APIContext) {
	name := ctx.Repo().Repository.DefaultBranch
	if name == "" {
		writeNotFound(ctx, exNoSuchBranch, fmt.Sprintf("Repository %s has no default branch.", ctx.Repo().Repository.LowerName))
		return
	}
	ctx.JSON(http.StatusOK, &Ref{ID: git.BranchPrefix + name, DisplayID: name, Type: "BRANCH"})
}

// tagRefs reads the tags of the repository with one git call: refs/tags itself (at most count of them, if count is
// above 0), or the one tag `exact`.
func tagRefs(ctx *context.APIContext, byModification bool, exact string, count int) ([]*Ref, error) {
	cmd := git.NewCommand(ctx, "for-each-ref", "--format=%(refname:lstrip=2)%00%(objecttype)%00%(objectname)%00%(*objectname)")
	if count > 0 {
		cmd.AddOptionFormat("--count=%d", count)
	}
	if byModification {
		cmd.AddArguments("--sort=-creatordate")
	} else {
		cmd.AddArguments("--sort=refname")
	}
	if exact != "" {
		cmd.AddDynamicArguments(git.TagPrefix + exact)
	} else {
		cmd.AddArguments(git.TagPrefix)
	}
	stdout, _, err := cmd.RunStdString(&git.RunOpts{Dir: ctx.Repo().GitRepo.Path})
	if err != nil {
		return nil, err
	}
	var refs []*Ref
	for line := range strings.SplitSeq(stdout, "\n") {
		fields := strings.Split(line, "\x00")
		if len(fields) != 4 || (exact != "" && fields[0] != exact) {
			continue
		}
		ref := &Ref{ID: git.TagPrefix + fields[0], DisplayID: fields[0], Type: "TAG", LatestCommit: fields[2], LatestChangeset: fields[2]}
		if fields[1] == "tag" { // annotated: the tag object, and the commit it points to
			hash := fields[2]
			ref.Hash = &hash
			if fields[3] != "" {
				ref.LatestCommit, ref.LatestChangeset = fields[3], fields[3]
			}
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// ListTags lists the tags, by name (orderBy ALPHABETICAL, the default) or newest first (MODIFICATION); filterText
// narrows them by name.
func ListTags(ctx *context.APIContext) {
	start, limit := pageParams(ctx)
	if ctx.Repo().Repository.IsEmpty {
		ctx.JSON(http.StatusOK, newPage([]*Ref{}, start, limit))
		return
	}
	filter := strings.ToLower(ctx.FormTrim("filterText"))
	count := 0 // a filter is applied after git, so it reads every tag
	if filter == "" {
		count = start + limit + 1
	}
	refs, err := tagRefs(ctx, strings.EqualFold(ctx.FormString("orderBy"), "MODIFICATION"), "", count)
	if err != nil {
		serverError(ctx, "ListTags", err)
		return
	}
	if filter != "" {
		refs = slices.DeleteFunc(refs, func(r *Ref) bool { return !strings.Contains(strings.ToLower(r.DisplayID), filter) })
	}
	refs = refs[min(start, len(refs)):]
	ctx.JSON(http.StatusOK, newPage(refs[:min(limit+1, len(refs))], start, limit))
}

// GetTag answers one tag; its name may hold slashes.
func GetTag(ctx *context.APIContext) {
	name := ctx.Params("*")
	var refs []*Ref
	var err error
	if !ctx.Repo().Repository.IsEmpty && name != "" && !hasControl(name) && git.IsValidRefPattern(name) {
		refs, err = tagRefs(ctx, false, name, 0)
	}
	if err != nil {
		serverError(ctx, "GetTag", err)
		return
	}
	if len(refs) == 0 {
		writeNotFound(ctx, exNoSuchTag, fmt.Sprintf("Tag %s does not exist in this repository.", name))
		return
	}
	ctx.JSON(http.StatusOK, refs[0])
}
