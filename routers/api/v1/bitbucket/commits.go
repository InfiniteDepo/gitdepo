// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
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
	repo := ctx.Repo().Repository
	until := ctx.FormString("until")
	if until == "" {
		if repo.IsEmpty {
			start, limit := pageParams(ctx)
			ctx.JSON(http.StatusOK, newPage([]*Commit{}, start, limit))
			return
		}
		until = repo.DefaultBranch
	}
	listCommits(ctx, until, ctx.FormString("since"))
}

// listCommits lists the commits reachable from until and not from since (if given).
func listCommits(ctx *context.APIContext, until, since string) {
	start, limit := pageParams(ctx)
	head, ok := getCommit(ctx, until)
	if !ok {
		return
	}
	cmd := git.NewCommand(ctx, "log", "-z", "--no-color", "--format="+logFormat).
		AddOptionFormat("--skip=%d", start).
		AddOptionFormat("--max-count=%d", limit+1)
	switch strings.ToLower(ctx.FormString("merges")) {
	case "exclude":
		cmd.AddArguments("--no-merges")
	case "only":
		cmd.AddArguments("--merges")
	}
	cmd.AddDynamicArguments(head.ID.String())
	if since != "" {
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
	commits, parseErr := parseLog(stdout)
	if parseErr != nil {
		serverError(ctx, "ListCommits", parseErr)
		return
	}
	ctx.JSON(http.StatusOK, newPage(commits, start, limit))
}

// logFormat prints a commit as one field per line, the message last, so a newline in it can't shift the others (git
// keeps newlines out of names and addresses); -z ends each commit with a NUL, which a message can't hold.
const logFormat = "%H%n%P%n%an%n%ae%n%at%n%cn%n%ce%n%ct%n%B"

// parseLog reads the commits git log printed with logFormat.
func parseLog(out string) ([]*Commit, error) {
	commits := []*Commit{}
	for record := range strings.SplitSeq(out, "\x00") {
		if record == "" {
			continue
		}
		f := strings.SplitN(record, "\n", 9)
		if len(f) != 9 {
			return nil, fmt.Errorf("unexpected git log record %q", record)
		}
		authorTime, err1 := strconv.ParseInt(f[4], 10, 64)
		committerTime, err2 := strconv.ParseInt(f[7], 10, 64)
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		c := &Commit{
			ID:                 f[0],
			DisplayID:          displayID(f[0]),
			Author:             Person{Name: f[2], EmailAddress: f[3]},
			AuthorTimestamp:    authorTime * 1000,
			Committer:          Person{Name: f[5], EmailAddress: f[6]},
			CommitterTimestamp: committerTime * 1000,
			Message:            strings.TrimRight(f[8], "\n"),
			Parents:            []MinimalCommit{},
		}
		for p := range strings.FieldsSeq(f[1]) {
			c.Parents = append(c.Parents, MinimalCommit{ID: p, DisplayID: displayID(p)})
		}
		commits = append(commits, c)
	}
	return commits, nil
}

// GetCommit answers one commit.
func GetCommit(ctx *context.APIContext) {
	if c, ok := getCommit(ctx, ctx.Params("commitId")); ok {
		ctx.JSON(http.StatusOK, toCommit(c))
	}
}
