// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"fmt"
	"net/http"
	"strings"

	"forgejo.org/modules/git"
	"forgejo.org/services/context"
)

// Person is Bitbucket's RestPerson.
type Person struct {
	Name         string `json:"name"`
	EmailAddress string `json:"emailAddress"`
}

// MinimalCommit is Bitbucket's RestMinimalCommit.
type MinimalCommit struct {
	ID        string `json:"id"`
	DisplayID string `json:"displayId"`
}

// Commit is Bitbucket's RestCommit; times are in milliseconds.
type Commit struct {
	ID                 string          `json:"id"`
	DisplayID          string          `json:"displayId"`
	Author             Person          `json:"author"`
	AuthorTimestamp    int64           `json:"authorTimestamp"`
	Committer          Person          `json:"committer"`
	CommitterTimestamp int64           `json:"committerTimestamp"`
	Message            string          `json:"message"`
	Parents            []MinimalCommit `json:"parents"`
}

// displayID is Bitbucket's short commit ID.
func displayID(id string) string {
	return id[:min(11, len(id))]
}

func toCommit(c *git.Commit) *Commit {
	out := &Commit{
		ID:        c.ID.String(),
		DisplayID: displayID(c.ID.String()),
		Message:   strings.TrimRight(c.CommitMessage, "\n"),
		Parents:   make([]MinimalCommit, 0, len(c.Parents)),
	}
	if c.Author != nil {
		out.Author = Person{Name: c.Author.Name, EmailAddress: c.Author.Email}
		out.AuthorTimestamp = c.Author.When.UnixMilli()
	}
	if c.Committer != nil {
		out.Committer = Person{Name: c.Committer.Name, EmailAddress: c.Committer.Email}
		out.CommitterTimestamp = c.Committer.When.UnixMilli()
	}
	for _, p := range c.Parents {
		out.Parents = append(out.Parents, MinimalCommit{ID: p.String(), DisplayID: displayID(p.String())})
	}
	return out
}

// getCommit resolves a commit ID or ref name to its commit; ok false is answered.
func getCommit(ctx *context.APIContext, rev string) (*git.Commit, bool) {
	var commit *git.Commit
	var err error = git.ErrNotExist{ID: rev}
	if rev != "" && !hasControl(rev) && !strings.HasPrefix(rev, "-") {
		commit, err = ctx.Repo().GitRepo.GetCommit(rev)
	}
	if git.IsErrNotExist(err) {
		writeNotFound(ctx, exNoSuchCommit, fmt.Sprintf("Commit '%s' does not exist in repository '%s'.", rev, ctx.Repo().Repository.LowerName))
		return nil, false
	} else if err != nil {
		serverError(ctx, "GetCommit", err)
		return nil, false
	}
	return commit, true
}

// ListCommits lists the commits reachable from `until` (the default branch by default) and not from `since`, newest
// first; `path` keeps those that change it, `merges` is include (default), exclude or only.
func ListCommits(ctx *context.APIContext) {
	start, limit := pageParams(ctx)
	repo := ctx.Repo().Repository
	until := ctx.FormString("until")
	if until == "" {
		if repo.IsEmpty {
			ctx.JSON(http.StatusOK, newPage([]*Commit{}, start, limit))
			return
		}
		until = repo.DefaultBranch
	}
	head, ok := getCommit(ctx, until)
	if !ok {
		return
	}
	cmd := git.NewCommand(ctx, "rev-list").
		AddOptionFormat("--skip=%d", start).
		AddOptionFormat("--max-count=%d", limit+1)
	switch strings.ToLower(ctx.FormString("merges")) {
	case "exclude":
		cmd.AddArguments("--no-merges")
	case "only":
		cmd.AddArguments("--merges")
	}
	cmd.AddDynamicArguments(head.ID.String())
	if since := ctx.FormString("since"); since != "" {
		base, ok := getCommit(ctx, since)
		if !ok {
			return
		}
		cmd.AddDynamicArguments("^" + base.ID.String())
	}
	if path := ctx.FormString("path"); path != "" {
		cmd.AddDashesAndList(path)
	}
	stdout, _, err := cmd.RunStdString(&git.RunOpts{Dir: ctx.Repo().GitRepo.Path})
	if err != nil {
		serverError(ctx, "ListCommits", err)
		return
	}
	commits := make([]*Commit, 0, limit+1)
	for id := range strings.FieldsSeq(stdout) {
		c, err := ctx.Repo().GitRepo.GetCommit(id)
		if err != nil {
			serverError(ctx, "GetCommit", err)
			return
		}
		commits = append(commits, toCommit(c))
	}
	ctx.JSON(http.StatusOK, newPage(commits, start, limit))
}

// GetCommit answers one commit.
func GetCommit(ctx *context.APIContext) {
	if c, ok := getCommit(ctx, ctx.Params("commitId")); ok {
		ctx.JSON(http.StatusOK, toCommit(c))
	}
}
