// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	api_repo "forgejo.org/routers/api/v1/repo"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// historyBlameLines is the length of blame.txt in the synthetic history.
const historyBlameLines = 1500

// pushSyntheticHistory pushes a history of 3000 commits on main, made with git fast-import, to dst and returns the
// commit ID of each mark (mark k = commit k):
//   - every commit changes counter.txt;
//   - old.txt is created by commit 1, changed by 100, … 900 and renamed to new.txt by 1000, which is changed by
//     1100, … 3000;
//   - blame.txt (1500 lines), dir/{a,b}.txt, ä.txt and -dash.txt come from commit 1, line 1200 of blame.txt is
//     changed by 2500;
//   - side branches off commit 1000 (mark 3001), lonely is an unrelated root (mark 3002).
func pushSyntheticHistory(t *testing.T, dst *url.URL) map[int]string {
	var s strings.Builder
	file := func(name, content string) {
		fmt.Fprintf(&s, "M 100644 inline %s\ndata %d\n%s\n", name, len(content), content)
	}
	commit := func(ref string, mark, from int) {
		msg := "commit " + strconv.Itoa(mark)
		fmt.Fprintf(&s, "commit %s\nmark :%d\ncommitter Tester <tester@example.com> %d +0000\ndata %d\n%s\n", ref, mark, 1700000000+mark, len(msg), msg)
		if from > 0 {
			fmt.Fprintf(&s, "from :%d\n", from)
		}
	}
	blame := make([]string, historyBlameLines)
	for i := range blame {
		blame[i] = fmt.Sprintf("line %d", i+1)
	}
	for k := 1; k <= 3000; k++ {
		commit("refs/heads/main", k, k-1)
		file("counter.txt", fmt.Sprintf("%d\n", k))
		switch {
		case k == 1:
			file("old.txt", "v1\n")
			file("blame.txt", strings.Join(blame, "\n")+"\n")
			file("dir/a.txt", "a\n")
			file("dir/b.txt", "b\n")
			file("ä.txt", "ä\n")
			file("-dash.txt", "dash\n")
		case k == 1000:
			s.WriteString("D old.txt\n")
			file("new.txt", "v900\n")
		case k%100 == 0 && k < 1000:
			file("old.txt", fmt.Sprintf("v%d\n", k))
		case k%100 == 0:
			file("new.txt", fmt.Sprintf("w%d\n", k))
		}
		if k == 2500 {
			blame[1199] = "changed"
			file("blame.txt", strings.Join(blame, "\n")+"\n")
		}
	}
	commit("refs/heads/side", 3001, 1000)
	file("side.txt", "side\n")
	commit("refs/heads/lonely", 3002, 0)
	file("lonely.txt", "lonely\n")

	dir := t.TempDir()
	require.NoError(t, git.InitRepository(t.Context(), dir, false, git.Sha1ObjectFormat.Name()))
	marks := filepath.Join(t.TempDir(), "marks")
	_, _, err := git.NewCommand(t.Context(), "fast-import", "--quiet").AddOptionFormat("--export-marks=%s", marks).
		RunStdString(&git.RunOpts{Dir: dir, Stdin: strings.NewReader(s.String())})
	require.NoError(t, err)
	doGitAddRemote(dir, "origin", dst)(t)
	doGitPushTestRepository(dir, "origin", "main", "side", "lonely")(t)

	data, rerr := os.ReadFile(marks)
	require.NoError(t, rerr)
	ids := map[int]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		mark, id, _ := strings.Cut(strings.TrimPrefix(line, ":"), " ")
		n, err := strconv.Atoi(mark)
		require.NoError(t, err)
		ids[n] = id
	}
	return ids
}

func TestAPIRepoHistory(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		ctx := NewAPITestContext(t, "user2", "history", auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
		doAPICreateRepository(ctx, &api.CreateRepoOption{Name: "history", Private: true, DefaultBranch: "main"}, git.Sha1ObjectFormat)(t)
		dst := *u
		dst.Path = "/user2/history.git"
		dst.User = url.UserPassword("user2", userPassword)
		ids := pushSyntheticHistory(t, &dst)

		token := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
		base := "/api/v1/repos/user2/history"
		get := func(t *testing.T, path string, status int, v any) *http.Response {
			t.Helper()
			resp := MakeRequest(t, NewRequest(t, "GET", base+path).AddTokenAuth(token), status)
			if v != nil {
				DecodeJSON(t, resp, v)
			}
			return resp.Result()
		}
		noDetails := "&stat=false&verification=false&files=false"
		shas := func(commits []*api.Commit) []string {
			r := []string{}
			for _, c := range commits {
				r = append(r, c.SHA)
			}
			return r
		}

		t.Run("permissions", func(t *testing.T) {
			paths := []string{
				"/blame/blame.txt",
				"/file-contents?path=counter.txt",
				"/git/is-ancestor?ancestor=main&descendant=main",
				"/git/merge-base?base=main&head=side",
				"/commits?path=new.txt&follow=true",
			}
			other := getUserToken(t, "user4", auth_model.AccessTokenScopeReadRepository)
			userOnly := getUserToken(t, "user2", auth_model.AccessTokenScopeReadUser)
			publicOnly := getUserToken(t, "user2", auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadRepository)
			for _, p := range paths {
				MakeRequest(t, NewRequest(t, "GET", base+p), http.StatusNotFound)
				MakeRequest(t, NewRequest(t, "GET", base+p).AddTokenAuth(other), http.StatusNotFound)
				MakeRequest(t, NewRequest(t, "GET", base+p).AddTokenAuth(publicOnly), http.StatusNotFound)
				MakeRequest(t, NewRequest(t, "GET", base+p).AddTokenAuth(userOnly), http.StatusForbidden)
				MakeRequest(t, NewRequest(t, "GET", base+p).AddTokenAuth(token), http.StatusOK)
			}
		})

		t.Run("blame", func(t *testing.T) {
			var blame api.Blame
			get(t, "/blame/blame.txt", http.StatusOK, &blame)
			assert.Equal(t, ids[3000], blame.SHA)
			assert.Equal(t, historyBlameLines, blame.TotalLines)
			assert.Equal(t, 1, blame.From)
			assert.Equal(t, 1000, blame.To)
			require.Len(t, blame.Ranges, 1)
			assert.Equal(t, ids[1], blame.Ranges[0].SHA)
			assert.Len(t, blame.Ranges[0].Lines, 1000)
			assert.Equal(t, "line 1000", blame.Ranges[0].Lines[999])

			// the second page is cut at the end of the file
			blame = api.Blame{}
			get(t, "/blame/blame.txt?from=1001&to=5000", http.StatusOK, &blame)
			assert.Equal(t, 1001, blame.From)
			assert.Equal(t, historyBlameLines, blame.To)
			require.Len(t, blame.Ranges, 3)
			assert.Equal(t, api.BlameRange{From: 1200, To: 1200, SHA: ids[2500], Lines: []string{"changed"}}, *blame.Ranges[1])
			assert.Equal(t, 1201, blame.Ranges[2].From)
			assert.Equal(t, historyBlameLines, blame.Ranges[2].To)
			require.Len(t, blame.Commits, 2)
			assert.Equal(t, ids[2500], blame.Commits[1].SHA)
			assert.Equal(t, "commit 2500", blame.Commits[1].Summary)
			assert.Equal(t, "tester@example.com", blame.Commits[1].Author.Email)
			assert.Equal(t, "2023-11-14T22:55:00Z", blame.Commits[1].Author.Date)
			assert.Equal(t, ids[2499], blame.Commits[1].PreviousSHA)

			// an explicit to is capped at 1000 lines too
			blame = api.Blame{}
			get(t, "/blame/blame.txt?from=1&to=5000", http.StatusOK, &blame)
			assert.Equal(t, 1000, blame.To)
			assert.Len(t, blame.Ranges[0].Lines, 1000)

			// a path git would quote comes back as it is
			blame = api.Blame{}
			get(t, "/blame/"+url.PathEscape("ä.txt"), http.StatusOK, &blame)
			assert.Equal(t, "ä.txt", blame.Path)
			require.Len(t, blame.Commits, 1)
			assert.Equal(t, "ä.txt", blame.Commits[0].Path)

			// at an older ref
			blame = api.Blame{}
			get(t, "/blame/blame.txt?from=1200&to=1200&ref="+ids[2499], http.StatusOK, &blame)
			assert.Equal(t, ids[1], blame.Ranges[0].SHA)

			for _, p := range []string{"from=0", "from=x", "from=10&to=9", "from=1501"} {
				get(t, "/blame/blame.txt?"+p, http.StatusUnprocessableEntity, nil)
			}
			get(t, "/blame/dir", http.StatusUnprocessableEntity, nil)
			get(t, "/blame/missing.txt", http.StatusNotFound, nil)
			get(t, "/blame/blame.txt?ref=nope", http.StatusNotFound, nil)
			get(t, "/blame/blame.txt?ref="+url.QueryEscape("main\n"+ids[1]), http.StatusUnprocessableEntity, nil)

			defer test.MockVariableValue(&setting.UI.MaxDisplayFileSize, int64(100))()
			get(t, "/blame/blame.txt", http.StatusUnprocessableEntity, nil)
		})

		t.Run("path history follows renames", func(t *testing.T) {
			var want []string
			for k := 3000; k >= 100; k -= 100 {
				want = append(want, ids[k])
			}
			want = append(want, ids[1])
			require.Len(t, want, 31)

			var got []string
			for page := 1; ; page++ {
				var commits []*api.Commit
				resp := get(t, fmt.Sprintf("/commits?path=new.txt&follow=true&limit=10&page=%d", page)+noDetails, http.StatusOK, &commits)
				assert.Empty(t, resp.Header.Get("X-Total"))
				got = append(got, shas(commits)...)
				if resp.Header.Get("X-HasMore") != "true" {
					assert.Equal(t, 4, page)
					break
				}
				require.Less(t, page, 4)
			}
			assert.Equal(t, want, got)

			// without follow the history stops at the rename
			var commits []*api.Commit
			resp := get(t, "/commits?path=new.txt&limit=50"+noDetails, http.StatusOK, &commits)
			assert.Equal(t, "21", resp.Header.Get("X-Total"))
			assert.Equal(t, want[:21], shas(commits))

			// with a page size below the git range size, page 2 starts after page 1
			commits = nil
			get(t, "/commits?path=new.txt&limit=5&page=2"+noDetails, http.StatusOK, &commits)
			assert.Equal(t, want[5:10], shas(commits))

			// the rename shows in the changed files as the old path removed and the new one added
			commits = nil
			get(t, "/commits?path=new.txt&follow=true&sha="+ids[1000]+"&limit=1&stat=false&verification=false", http.StatusOK, &commits)
			require.Len(t, commits, 1)
			assert.ElementsMatch(t, []*api.CommitAffectedFiles{
				{Filename: "counter.txt", Status: "modified"},
				{Filename: "new.txt", Status: "added"},
				{Filename: "old.txt", Status: "removed"},
			}, commits[0].Files)

			get(t, "/commits?path=new.txt&follow=true&not=side", http.StatusUnprocessableEntity, nil)
			get(t, "/commits?path=missing.txt&follow=true", http.StatusNotFound, nil)

			// the path is a file name, never a pathspec
			for _, p := range []string{"*.txt", ":/", ":(icase)NEW.TXT", ":(exclude)new.txt", "new.tx?"} {
				get(t, "/commits?follow=true&path="+url.QueryEscape(p), http.StatusNotFound, nil)
			}
			for _, p := range []string{".", "/", ".git/config"} {
				get(t, "/commits?follow=true&path="+url.QueryEscape(p), http.StatusUnprocessableEntity, nil)
			}
			commits = nil
			get(t, "/commits?follow=true&path=-dash.txt"+noDetails, http.StatusOK, &commits)
			assert.Equal(t, []string{ids[1]}, shas(commits))
			get(t, "/commits?follow=true&path=new.txt&sha="+url.QueryEscape("main\n"+ids[1]), http.StatusUnprocessableEntity, nil)

			// a page may skip at most MaxFollowSkip commits
			get(t, fmt.Sprintf("/commits?path=new.txt&follow=true&limit=10&page=%d", api_repo.MaxFollowSkip/10+1)+noDetails, http.StatusOK, nil)
			get(t, fmt.Sprintf("/commits?path=new.txt&follow=true&limit=10&page=%d", api_repo.MaxFollowSkip/10+2), http.StatusUnprocessableEntity, nil)
			// a page whose skip overflows int is refused too, not served as page 1
			get(t, fmt.Sprintf("/commits?path=new.txt&follow=true&limit=10&page=%d", math.MaxInt/5), http.StatusUnprocessableEntity, nil)
		})

		t.Run("commits between two refs", func(t *testing.T) {
			// the existing list covers it: sha=<head>&not=<base>
			var commits []*api.Commit
			resp := get(t, "/commits?sha=main&not="+ids[2990]+"&limit=50"+noDetails, http.StatusOK, &commits)
			assert.Equal(t, "10", resp.Header.Get("X-Total"))
			require.Len(t, commits, 10)
			assert.Equal(t, ids[3000], commits[0].SHA)
			assert.Equal(t, ids[2991], commits[9].SHA)
		})

		t.Run("ancestry and merge base", func(t *testing.T) {
			for _, tc := range []struct {
				a, b string
				want bool
			}{
				{ids[1000], "main", true},
				{"main", ids[1000], false},
				{"main", "main", true},
				{"side", "main", false},
				{"lonely", "main", false},
			} {
				var r api.CommitAncestry
				get(t, "/git/is-ancestor?ancestor="+tc.a+"&descendant="+tc.b, http.StatusOK, &r)
				assert.Equal(t, tc.want, r.IsAncestor, "%s %s", tc.a, tc.b)
				assert.Len(t, r.Ancestor, 40)
			}

			var mb api.MergeBase
			get(t, "/git/merge-base?base=main&head=side", http.StatusOK, &mb)
			assert.Equal(t, api.MergeBase{Base: ids[3000], Head: ids[3001], MergeBase: ids[1000]}, mb)
			mb = api.MergeBase{}
			get(t, "/git/merge-base?base=main&head=lonely", http.StatusOK, &mb)
			assert.Empty(t, mb.MergeBase)

			get(t, "/git/is-ancestor?ancestor=main", http.StatusUnprocessableEntity, nil)
			get(t, "/git/merge-base?base=main&head=nope", http.StatusNotFound, nil)
		})

		t.Run("file contents batch", func(t *testing.T) {
			var batch api.FileContentsBatch
			get(t, "/file-contents?ref="+ids[2000]+"&path=counter.txt&path=dir&path=missing.txt&path=.git/config&path=blame.txt", http.StatusOK, &batch)
			assert.Equal(t, ids[2000], batch.SHA)
			require.Len(t, batch.Files, 5)

			counter := batch.Files[0]
			require.NotNil(t, counter.Contents)
			assert.Equal(t, "file", counter.Contents.Type)
			assert.Equal(t, "MjAwMAo=", *counter.Contents.Content) // "2000\n" at that commit
			assert.Equal(t, ids[2000], counter.Contents.LastCommitSHA)

			d := batch.Files[1]
			require.NotNil(t, d.Contents)
			assert.Equal(t, "dir", d.Contents.Type)
			require.Len(t, d.Entries, 2)
			assert.Equal(t, "dir/a.txt", d.Entries[0].Path)
			assert.Equal(t, "blob", d.Entries[0].Type)

			assert.Equal(t, "not_found", batch.Files[2].Error)
			assert.Nil(t, batch.Files[2].Contents)
			assert.Equal(t, "invalid_path", batch.Files[3].Error)
			assert.NotNil(t, batch.Files[4].Contents.Content)
			assert.False(t, batch.Files[4].ContentOmitted)

			t.Run("size budget", func(t *testing.T) {
				defer test.MockVariableValue(&setting.API.DefaultMaxBlobSize, int64(100))()
				batch := api.FileContentsBatch{}
				get(t, "/file-contents?path=counter.txt&path=blame.txt&path=dir/a.txt", http.StatusOK, &batch)
				require.Len(t, batch.Files, 3)
				assert.NotNil(t, batch.Files[0].Contents.Content)
				assert.True(t, batch.Files[1].ContentOmitted)
				assert.Nil(t, batch.Files[1].Contents.Content)
				// a smaller later file still fits
				assert.False(t, batch.Files[2].ContentOmitted)
				assert.Equal(t, "YQo=", *batch.Files[2].Contents.Content)
			})

			t.Run("repeated paths", func(t *testing.T) {
				batch := api.FileContentsBatch{}
				get(t, "/file-contents?path=counter.txt&path=dir&path=counter.txt&path=./counter.txt&path=dir/", http.StatusOK, &batch)
				require.Len(t, batch.Files, 2)
				assert.Equal(t, "counter.txt", batch.Files[0].Path)
				assert.Equal(t, "dir", batch.Files[1].Path)
			})

			get(t, "/file-contents?path=counter.txt&ref="+url.QueryEscape("main\n"+ids[1]), http.StatusUnprocessableEntity, nil)

			t.Run("entries cap", func(t *testing.T) {
				defer test.MockVariableValue(&setting.API.DefaultGitTreesPerPage, 1)()
				batch := api.FileContentsBatch{}
				get(t, "/file-contents?path=dir", http.StatusOK, &batch)
				assert.Len(t, batch.Files[0].Entries, 1)
				assert.True(t, batch.Files[0].EntriesTruncated)
			})

			t.Run("path count", func(t *testing.T) {
				get(t, "/file-contents", http.StatusUnprocessableEntity, nil)
				defer test.MockVariableValue(&setting.API.MaxResponseItems, 2)()
				get(t, "/file-contents?path=a&path=b&path=c", http.StatusUnprocessableEntity, nil)
			})
		})

		t.Run("timeout", func(t *testing.T) {
			defer test.MockVariableValue(&git.HistoryTimeout, time.Nanosecond)()
			for _, p := range []string{
				"/file-contents?path=counter.txt&path=dir",
				"/blame/blame.txt",
				"/commits?path=new.txt&follow=true",
			} {
				resp := get(t, p, http.StatusServiceUnavailable, nil)
				assert.Equal(t, "60", resp.Header.Get("Retry-After"), p)
			}
		})

		t.Run("repository by ID", func(t *testing.T) {
			r := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: 2, LowerName: "history"})
			var blame api.Blame
			resp := MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/repositories/%d/blame/blame.txt?from=1200&to=1200", r.ID)).AddTokenAuth(token), http.StatusOK)
			DecodeJSON(t, resp, &blame)
			assert.Equal(t, ids[2500], blame.Ranges[0].SHA)
			MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/repositories/%d/git/merge-base?base=main&head=side", r.ID)), http.StatusNotFound)
		})
	})
}
