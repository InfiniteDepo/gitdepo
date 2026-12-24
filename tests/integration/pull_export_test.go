// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/services/pullexport"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gitInput runs git in dir with stdin and returns its trimmed output.
func gitInput(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	require.NoError(t, err, "git %v", args)
	return strings.TrimSpace(string(out))
}

func gitHas(dir, object string) bool {
	cmd := exec.Command("git", "cat-file", "-e", object)
	cmd.Dir = dir
	return cmd.Run() == nil
}

// pullSummary is what a restored pull request must keep, without the IDs of the instance.
type pullSummary struct {
	Number                                                        int64
	PosterID                                                      int64
	OriginalAuthor, Title, Content, HeadBranch, BaseBranch        string
	HeadCommit, MergeBase, MergedCommitID                         string
	Created, Updated                                              int64
	HasMerged, IsClosed                                           bool
	Labels, Comments, Reviews, Tasks                              []string
	CodeCommentsWithReview, TasksWithComment, MilestoneName, Note string
}

func summarize(doc *pullexport.Document) map[int64]pullSummary {
	known := map[int64]bool{}
	for _, u := range doc.Users {
		known[u.ID] = true
	}
	// a user deleted before the export is the ghost user
	poster := func(id int64) int64 {
		if id > 0 && !known[id] {
			return user_model.GhostUserID
		}
		return id
	}
	labels, milestones := map[int64]string{}, map[int64]string{}
	for _, l := range doc.Labels {
		labels[l.ID] = l.Name
	}
	for _, m := range doc.Milestones {
		milestones[m.ID] = m.Name
	}
	out := map[int64]pullSummary{}
	for _, p := range doc.PullRequests {
		s := pullSummary{
			Number: p.Number, PosterID: poster(p.PosterID), OriginalAuthor: p.OriginalAuthor, Title: p.Title, Content: p.Content,
			HeadBranch: p.HeadBranch, BaseBranch: p.BaseBranch, HeadCommit: p.HeadCommit, MergeBase: p.MergeBase,
			MergedCommitID: p.MergedCommitID, Created: p.Created.Unix(), Updated: p.Updated.Unix(), HasMerged: p.HasMerged,
			IsClosed: p.IsClosed, MilestoneName: milestones[p.MilestoneID],
		}
		if !p.IsClosed {
			// the pull request check of the restored repository computes it again
			s.MergeBase = ""
		}
		for _, id := range p.LabelIDs {
			s.Labels = append(s.Labels, labels[id])
		}
		reviews, comments := map[int64]bool{}, map[int64]bool{}
		for _, r := range p.Reviews {
			reviews[r.ID] = true
			s.Reviews = append(s.Reviews, fmt.Sprintf("%d %d %q %t %t %d", r.Type, poster(r.PosterID), r.Content, r.Official, r.Stale, r.Created.Unix()))
		}
		linked := 0
		for _, c := range p.Comments {
			comments[c.ID] = true
			if reviews[c.ReviewID] {
				linked++
			}
			s.Comments = append(s.Comments, fmt.Sprintf("%d %d %q %s:%d+%d %s %t %q %d", c.Type, poster(c.PosterID), c.Content,
				c.TreePath, c.Line, c.ExtraLinesCount, c.CommitSHA, c.Invalidated, c.Patch, c.Created.Unix()))
		}
		s.CodeCommentsWithReview = fmt.Sprint(linked)
		withComment := 0
		for _, task := range p.Tasks {
			if comments[task.CommentID] {
				withComment++
			}
			s.Tasks = append(s.Tasks, fmt.Sprintf("%q %d %d %t", task.Content, task.CreatorID, task.AssigneeID, task.IsDone))
		}
		s.TasksWithComment = fmt.Sprint(withComment)
		out[p.Number] = s
	}
	return out
}

func TestPullExportRoundTrip(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		ctx := t.Context()
		token := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin, auth_model.AccessTokenScopeWriteRepository)
		src := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

		// a pull request head no branch reaches, a task made from an outdated inline comment, a milestone
		dir := src.RepoPath()
		headOnly := gitInput(t, dir, "", "commit-tree", "-p", "master", "-m", "only the pull ref has this", "master^{tree}")
		gitInput(t, dir, "", "update-ref", "refs/pull/3/head", headOnly)
		code := new(issues_model.Comment)
		has, err := db.GetEngine(ctx).Where("issue_id = 3 AND type = ?", issues_model.CommentTypeCode).Asc("id").Get(code)
		require.NoError(t, err)
		require.True(t, has, "fixture PR 3 has an inline comment")
		_, err = db.GetEngine(ctx).Exec("UPDATE comment SET invalidated = ? WHERE id = ?", true, code.ID)
		require.NoError(t, err)
		require.NoError(t, db.Insert(ctx, &issues_model.PullTask{IssueID: 3, CommentID: code.ID, Content: "answer the review", CreatorID: 2, AssigneeID: 1}))
		_, err = db.GetEngine(ctx).Exec("UPDATE issue SET milestone_id = 1 WHERE id = 3")
		require.NoError(t, err)

		// export through the internal route of `admin pull-export`
		since := auditSinceID(t)
		text, extra := private.PullExport(ctx, src.FullName())
		require.NoError(t, extra.Error)
		doc := new(pullexport.Document)
		require.NoError(t, json.Unmarshal([]byte(text), doc))
		repoOne(t, since, "repo.pulls.exported", src)
		assert.Equal(t, pullexport.Format, doc.Format)
		assert.Equal(t, pullexport.Version, doc.Version)
		assert.NotEmpty(t, doc.RefsBundle, "the head only refs/pull/3/head reaches is bundled")
		want := summarize(doc)
		require.Contains(t, want, int64(3))
		assert.Equal(t, headOnly, want[3].HeadCommit)
		assert.Equal(t, "1", want[3].TasksWithComment)
		assert.NotEmpty(t, want[3].Reviews)
		assert.NotEqual(t, "0", want[3].CodeCommentsWithReview)
		assert.Equal(t, "milestone1", want[3].MilestoneName)

		// an author this instance doesn't know: restored as the ghost user, with the name kept
		var pr2 *pullexport.PullRequest
		for _, p := range doc.PullRequests {
			if p.Number == 2 {
				pr2 = p
			}
		}
		require.NotNil(t, pr2)
		pr2.PosterID = 99999
		doc.Users = append(doc.Users, &pullexport.User{ID: 99999, Name: "left-the-company"})
		s := want[2]
		s.PosterID, s.OriginalAuthor = user_model.GhostUserID, "left-the-company"
		want[2] = s

		// the restored repository has the branches and tags only
		dst, err := repo_service.CreateRepositoryDirectly(ctx, owner, owner, repo_service.CreateRepoOptions{Name: "restored"})
		require.NoError(t, err)
		gitInput(t, dst.RepoPath(), "", "fetch", "--quiet", dir, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
		require.False(t, gitHas(dst.RepoPath(), headOnly))

		body, err := json.Marshal(doc)
		require.NoError(t, err)
		since = auditSinceID(t)
		req := NewRequestWithBody(t, "POST", fmt.Sprintf("/api/v1/admin/repos/%d/pulls/import", dst.ID), strings.NewReader(string(body))).
			SetHeader("Content-Type", "application/json").AddTokenAuth(token)
		report := new(pullexport.Report)
		DecodeJSON(t, MakeRequest(t, req, http.StatusOK), report)
		repoOne(t, since, "repo.pulls.imported", dst)
		assert.Len(t, report.Imported, len(doc.PullRequests))
		assert.Empty(t, report.Skipped)
		assert.Empty(t, report.MissingHeads)
		assert.Equal(t, []string{"left-the-company"}, report.GhostUsers)
		assert.Equal(t, headOnly, gitInput(t, dst.RepoPath(), "", "rev-parse", "refs/pull/3/head"))

		// exported again from the restored repository, the pull requests are the same
		resp := MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/repos/%d/pulls/export", dst.ID)).AddTokenAuth(token), http.StatusOK)
		restored := new(pullexport.Document)
		DecodeJSON(t, resp, restored)
		assert.Equal(t, want, summarize(restored))
		dstRepo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: dst.ID})
		assert.Equal(t, len(doc.PullRequests), dstRepo.NumPulls(ctx))

		// again: every number is taken now, nothing changes
		report = new(pullexport.Report)
		DecodeJSON(t, MakeRequest(t, NewRequestWithBody(t, "POST", fmt.Sprintf("/api/v1/admin/repos/%d/pulls/import", dst.ID), strings.NewReader(string(body))).
			SetHeader("Content-Type", "application/json").AddTokenAuth(token), http.StatusOK), report)
		assert.Empty(t, report.Imported)
		assert.Len(t, report.Skipped, len(doc.PullRequests))

		// only site administrators
		userToken := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteAdmin, auth_model.AccessTokenScopeWriteRepository)
		MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/repos/%d/pulls/export", src.ID)).AddTokenAuth(userToken), http.StatusForbidden)
	})
}
