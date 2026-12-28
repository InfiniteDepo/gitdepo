// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/testresults"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func junitReport(flipsFails bool) string {
	flips := `<testcase name="TestFlips" classname="pkg"/>`
	if flipsFails {
		flips = `<testcase name="TestFlips" classname="pkg" time="0.5"><failure message="boom &lt;b&gt;">stack line 1</failure></testcase>`
	}
	return `<?xml version="1.0"?><testsuites><testsuite name="pkg">` + flips +
		`<testcase name="TestStable" classname="pkg" time="0.25"/>` +
		`<testcase name="TestLater" classname="pkg"><skipped/></testcase>` +
		`</testsuite></testsuites>`
}

func TestActionsTestResults(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
			IsPrivate: true,
			Files: forgery.MapFS{
				".forgejo/workflows/test.yml": forgery.MapFile(
					"name: test\non: [workflow_dispatch]\njobs:\n  unit:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test\n",
				),
				".forgejo/workflows/matrix.yml": forgery.MapFile(
					"name: matrix\non: [workflow_dispatch]\njobs:\n  unit:\n    runs-on: ubuntu-latest\n" +
						"    strategy:\n      matrix:\n        os: [linux, windows]\n    steps:\n      - run: go test\n",
				),
			},
		})
		forgery.EnableRepoUnits(t, repo, unit_model.TypeActions)

		gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		workflow, err := actions_service.GetWorkflowFromCommit(gitRepo, "main", "test.yml")
		require.NoError(t, err)

		runner := newMockRunner()
		runner.registerAsRepoRunner(t, user2.Name, repo.Name, "mock-runner", []string{"ubuntu-latest"})

		upload := func(t *testing.T, token, name, body string, status int) *api.ActionTestReport {
			t.Helper()
			req := NewRequestWithBody(t, "POST", "/api/v1/actions/run/test_results?name="+url.QueryEscape(name), strings.NewReader(body))
			req.Header.Set("Content-Type", "application/xml")
			if token != "" {
				req.AddTokenAuth(token)
			}
			resp := MakeRequest(t, req, status)
			if status != http.StatusCreated {
				return nil
			}
			report := &api.ActionTestReport{}
			DecodeJSON(t, resp, report)
			return report
		}

		// two runs of the workflow on the same commit: TestFlips fails, then passes
		runTask := func(t *testing.T, flipsFails bool) *actions_model.ActionRun {
			_, _, err := workflow.Dispatch(db.DefaultContext, func(string) string { return "" }, repo, user2)
			require.NoError(t, err)
			task := runner.fetchTask(t)
			token := task.Secrets["FORGEJO_TOKEN"]

			report := upload(t, token, "unit.xml", junitReport(flipsFails), http.StatusCreated)
			if flipsFails {
				assert.Equal(t, api.ActionTestReport{ID: report.ID, Name: "unit.xml", Total: 3, Failed: 1, Skipped: 1, Passed: 1, Duration: 750}, *report)
			}

			resp := MakeRequest(t, NewRequestWithBody(t, "POST", "/api/v1/actions/run/test_results", strings.NewReader("not xml")).AddTokenAuth(token), http.StatusUnprocessableEntity)
			assert.Contains(t, resp.Body.String(), "not application/x-www-form-urlencoded")
			upload(t, token, "doctype", `<!DOCTYPE x [<!ENTITY a "b">]><testsuite/>`, http.StatusUnprocessableEntity)
			upload(t, token, "large", "<testsuite>"+strings.Repeat(" ", actions_service.MaxTestReportSize)+"</testsuite>", http.StatusUnprocessableEntity)

			runner.succeedAtTask(t, task)
			// the token of a finished task is refused
			upload(t, token, "late", junitReport(false), http.StatusUnauthorized)

			taskRow := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task.GetId()})
			require.NoError(t, taskRow.LoadJob(db.DefaultContext))
			require.NoError(t, taskRow.Job.LoadRun(db.DefaultContext))
			return taskRow.Job.Run
		}
		run1 := runTask(t, true)
		run2 := runTask(t, false)
		require.Equal(t, run1.CommitSHA, run2.CommitSHA)

		t.Run("not a job token", func(t *testing.T) {
			session := loginUser(t, "user2")
			token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			upload(t, token, "x", junitReport(false), http.StatusForbidden)
			upload(t, "", "x", junitReport(false), http.StatusForbidden)
		})

		testsLink := func(run *actions_model.ActionRun) string {
			return fmt.Sprintf("/%s/actions/runs/%d/tests", repo.FullName(), run.Index)
		}
		session := loginUser(t, "user2")

		t.Run("run view links the tests", func(t *testing.T) {
			resp := session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/%s/actions/runs/%d/jobs/0/attempt/1", repo.FullName(), run1.Index)), http.StatusOK)
			assert.Contains(t, resp.Body.String(), `data-tests-summary="1 failed, 1 passed, 1 skipped"`)
		})

		t.Run("tests tab", func(t *testing.T) {
			resp := session.MakeRequest(t, NewRequest(t, "GET", testsLink(run1)), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			items := doc.Find("#test-list .test-case")
			require.Equal(t, 3, items.Length())
			// failures first, then skipped, then passed
			assert.Equal(t, "TestFlips", items.Eq(0).Find(".test-name").Text())
			assert.Equal(t, "TestLater", items.Eq(1).Find(".test-name").Text())
			assert.Equal(t, "TestStable", items.Eq(2).Find(".test-name").Text())
			assert.Equal(t, "boom <b>", items.Eq(0).Find(".test-message").Text())
			assert.Equal(t, "stack line 1", items.Eq(0).Find(".test-details").Text())
			assert.Equal(t, 1, items.Eq(0).Find(".test-flaky").Length(), "failed on the commit it passed on in run 2")
			assert.Equal(t, 0, items.Eq(2).Find(".test-flaky").Length())

			resp = session.MakeRequest(t, NewRequest(t, "GET", testsLink(run1)+"?status=passed"), http.StatusOK)
			assert.Equal(t, 1, NewHTMLParser(t, resp.Body).Find("#test-list .test-case").Length())
			resp = session.MakeRequest(t, NewRequest(t, "GET", testsLink(run1)+"?q=stable"), http.StatusOK)
			assert.Equal(t, "TestStable", NewHTMLParser(t, resp.Body).Find("#test-list .test-name").Text())
		})

		t.Run("history", func(t *testing.T) {
			tc := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTestCase{RunID: run2.ID, Name: "TestFlips"})
			assert.Equal(t, testresults.StatusPassed, tc.Status)
			resp := session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("%s/%d", testsLink(run2), tc.ID)), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			assert.Equal(t, 2, doc.Find("#test-history .test-history-item").Length())
			assert.Equal(t, 2, doc.Find("#test-history .test-flaky").Length())

			// a test case is reached only through its own run
			session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("%s/%d", testsLink(run1), tc.ID)), http.StatusNotFound)
		})

		t.Run("matrix legs are separate tests", func(t *testing.T) {
			matrix, err := actions_service.GetWorkflowFromCommit(gitRepo, "main", "matrix.yml")
			require.NoError(t, err)
			_, _, err = matrix.Dispatch(db.DefaultContext, func(string) string { return "" }, repo, user2)
			require.NoError(t, err)
			// one leg fails TestFlips, the other passes it, on the same commit
			var run *actions_model.ActionRun
			for i := range 2 {
				task := runner.fetchTask(t)
				upload(t, task.Secrets["FORGEJO_TOKEN"], "unit.xml", junitReport(i == 0), http.StatusCreated)
				runner.succeedAtTask(t, task)
				row := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task.GetId()})
				require.NoError(t, row.LoadJob(db.DefaultContext))
				require.NoError(t, row.Job.LoadRun(db.DefaultContext))
				run = row.Job.Run
			}
			resp := session.MakeRequest(t, NewRequest(t, "GET", testsLink(run)+"?q=TestFlips"), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			assert.Equal(t, 2, doc.Find("#test-list .test-case").Length())
			assert.Equal(t, 0, doc.Find("#test-list .test-flaky").Length())

			failed := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTestCase{RunID: run.ID, Name: "TestFlips", Status: testresults.StatusFailed})
			resp = session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("%s/%d", testsLink(run), failed.ID)), http.StatusOK)
			assert.Equal(t, 1, NewHTMLParser(t, resp.Body).Find("#test-history .test-history-item").Length())
		})

		t.Run("permissions follow the run view", func(t *testing.T) {
			MakeRequest(t, NewRequest(t, "GET", testsLink(run1)), http.StatusNotFound)
			loginUser(t, "user5").MakeRequest(t, NewRequest(t, "GET", testsLink(run1)), http.StatusNotFound)
		})

		t.Run("deleting a run deletes its results", func(t *testing.T) {
			session.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/%s/actions/runs/%d/delete", repo.FullName(), run1.Index)), http.StatusOK)
			unittest.AssertNotExistsBean(t, &actions_model.ActionTestCase{RunID: run1.ID})
			unittest.AssertNotExistsBean(t, &actions_model.ActionTestReport{RunID: run1.ID})
			unittest.AssertExistsIf(t, true, &actions_model.ActionTestReport{RunID: run2.ID})
		})
	})
}
