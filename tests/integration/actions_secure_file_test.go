// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	quota_model "forgejo.org/models/quota"
	repo_model "forgejo.org/models/repo"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActionsSecureFiles(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}) // owner of org3
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		repo := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{
			Files: forgery.MapFS{
				".forgejo/workflows/dispatch.yml": forgery.MapFile(
					"on: [workflow_dispatch]\n" +
						"jobs:\n" +
						"  test:\n" +
						"    runs-on: secure-files\n" +
						"    steps:\n" +
						"      - run: echo helloworld\n",
				),
			},
		})
		forgery.EnableRepoUnits(t, repo, unit_model.TypeActions)
		token := getUserToken(t, user2.Name, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization)
		readToken := getUserToken(t, "user4", auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization)
		repoURL := fmt.Sprintf("/api/v1/repos/%s/actions/secure_files", repo.FullName())
		orgURL := "/api/v1/orgs/org3/actions/secure_files"

		upload := func(t *testing.T, url, tok string, content []byte, description string, status int) *api.ActionSecureFile {
			t.Helper()
			body := &bytes.Buffer{}
			w := multipart.NewWriter(body)
			part, err := w.CreateFormFile("file", "upload")
			require.NoError(t, err)
			_, err = part.Write(content)
			require.NoError(t, err)
			require.NoError(t, w.WriteField("description", description))
			require.NoError(t, w.Close())
			req := NewRequestWithBody(t, "PUT", url, body).AddTokenAuth(tok)
			req.Header.Add("Content-Type", w.FormDataContentType())
			resp := MakeRequest(t, req, status)
			if status != http.StatusOK && status != http.StatusCreated {
				return nil
			}
			assert.NotContains(t, resp.Body.String(), string(content))
			f := new(api.ActionSecureFile)
			DecodeJSON(t, resp, f)
			return f
		}

		// webUpload posts a file on a settings page; the page redirects whatever the outcome
		webUpload := func(t *testing.T, session *TestSession, link, name, content string) *httptest.ResponseRecorder {
			t.Helper()
			body := &bytes.Buffer{}
			w := multipart.NewWriter(body)
			require.NoError(t, w.WriteField("name", name))
			part, err := w.CreateFormFile("file", name)
			require.NoError(t, err)
			_, err = part.Write([]byte(content))
			require.NoError(t, err)
			require.NoError(t, w.Close())
			req := NewRequestWithBody(t, "POST", link, body)
			req.Header.Add("Content-Type", w.FormDataContentType())
			return session.MakeRequest(t, req, NoExpectedStatus)
		}

		// a binary file must not be mistaken for text
		repoCert := []byte("repo-cert\x00\x01\x02-content")
		orgCert := []byte("org-cert\x00-content")
		kubeconfig := "apiVersion: v1\nclusters:\n- cluster-secret-value-ABCDEFGH\n"
		repoShadow := "repo-shadow-text-ABCDEFGH"
		since := auditSinceID(t)

		t.Run("manage", func(t *testing.T) {
			f := upload(t, repoURL+"/cert.p12", token, []byte("first"), "signing", http.StatusCreated)
			assert.Equal(t, "cert.p12", f.Name)
			assert.Equal(t, int64(5), f.Size)
			f = upload(t, repoURL+"/cert.p12", token, repoCert, "signing cert", http.StatusOK)
			assert.Equal(t, int64(len(repoCert)), f.Size)
			assert.Equal(t, "signing cert", f.Description)
			assert.Len(t, f.SHA256, 64)
			assert.Nil(t, f.LastUsed)

			upload(t, orgURL+"/cert.p12", token, orgCert, "", http.StatusCreated)
			upload(t, orgURL+"/kube.conf", token, []byte("placeholder"), "", http.StatusCreated)
			upload(t, orgURL+"/kube.conf", token, []byte(kubeconfig), "cluster", http.StatusOK)

			// the content is stored encrypted
			stored := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionSecureFile{RepoID: repo.ID, Name: "cert.p12"})
			assert.NotContains(t, string(stored.Data), "repo-cert")

			resp := MakeRequest(t, NewRequest(t, "GET", repoURL).AddTokenAuth(token), http.StatusOK)
			assert.NotContains(t, resp.Body.String(), "repo-cert")
			var list []*api.ActionSecureFile
			DecodeJSON(t, resp, &list)
			require.Len(t, list, 1)
			assert.Equal(t, "cert.p12", list[0].Name)
			assert.Equal(t, "1", resp.Header().Get("X-Total-Count"))
			MakeRequest(t, NewRequest(t, "GET", repoURL+"/cert.p12").AddTokenAuth(token), http.StatusOK)
			MakeRequest(t, NewRequest(t, "GET", repoURL+"/nope").AddTokenAuth(token), http.StatusNotFound)

			resp = MakeRequest(t, NewRequest(t, "GET", orgURL).AddTokenAuth(token), http.StatusOK)
			DecodeJSON(t, resp, &list)
			assert.Len(t, list, 2)

			// refusals
			upload(t, repoURL+"/..hidden", token, []byte("x"), "", http.StatusUnprocessableEntity)
			upload(t, repoURL+"/empty", token, nil, "", http.StatusUnprocessableEntity)
			func() {
				defer test.MockVariableValue(&setting.Actions.SecureFileMaxSize, 4)()
				upload(t, repoURL+"/big", token, []byte("12345"), "", http.StatusUnprocessableEntity)
			}()
			func() {
				defer test.MockVariableValue(&setting.Actions.SecureFilesMaxPerScope, 1)()
				upload(t, repoURL+"/second", token, []byte("x"), "", http.StatusUnprocessableEntity)
				upload(t, repoURL+"/cert.p12", token, repoCert, "signing cert", http.StatusOK) // replacing is not one more
			}()
			// someone who doesn't own the repository or the organization
			upload(t, repoURL+"/x", readToken, []byte("x"), "", http.StatusForbidden)
			MakeRequest(t, NewRequest(t, "GET", orgURL).AddTokenAuth(readToken), http.StatusForbidden)

			// a text file of the repository shadows the organization's of the same name
			upload(t, repoURL+"/shadow.txt", token, []byte(repoShadow), "", http.StatusCreated)
			upload(t, orgURL+"/shadow.txt", token, []byte("org-shadow-text-ABCDEFGH"), "", http.StatusCreated)

			assert.Len(t, auditActions(t, since, "repo.actions_secure_file.created"), 2)
			assert.Len(t, auditActions(t, since, "repo.actions_secure_file.updated"), 2)
			created := auditActions(t, since, "org.actions_secure_file.created")
			require.Len(t, created, 3)
			assert.Equal(t, map[string]any{"name": "cert.p12", "size": float64(len(orgCert))}, auditData(t, created[0]))
			updated := auditActions(t, since, "org.actions_secure_file.updated")
			require.Len(t, updated, 1)
			assert.Equal(t, map[string]any{"name": "kube.conf", "size": float64(len(kubeconfig))}, auditData(t, updated[0]))
		})

		t.Run("quota", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Quota.Enabled, true)()
			ctx := db.DefaultContext
			// the stored secure files alone are over this limit
			_, err := quota_model.CreateRule(ctx, "secure-files-limit", 1, quota_model.LimitSubjects{quota_model.LimitSubjectSizeAssetsAll})
			require.NoError(t, err)
			defer func() { require.NoError(t, quota_model.DeleteRuleByName(ctx, "secure-files-limit")) }()
			group, err := quota_model.CreateGroup(ctx, "secure-files-group")
			require.NoError(t, err)
			defer func() { require.NoError(t, quota_model.DeleteGroupByName(ctx, "secure-files-group")) }()
			require.NoError(t, group.AddRuleByName(ctx, "secure-files-limit"))
			require.NoError(t, group.AddUserByID(ctx, org3.ID))
			defer func() { require.NoError(t, group.RemoveUserByID(ctx, org3.ID)) }()

			used, err := quota_model.GetUsedForUser(ctx, org3.ID)
			require.NoError(t, err)
			assert.EqualValues(t, len(repoCert)+len(repoShadow)+len(orgCert)+len(kubeconfig)+len("org-shadow-text-ABCDEFGH"), used.Size.Assets.SecureFiles)

			upload(t, repoURL+"/quota.bin", token, []byte("x"), "", http.StatusRequestEntityTooLarge)
			upload(t, orgURL+"/quota.bin", token, []byte("x"), "", http.StatusRequestEntityTooLarge)
			webUpload(t, loginUser(t, user2.Name), "/"+repo.FullName()+"/settings/actions/secure_files", "quota.bin", "x")
			unittest.AssertNotExistsBean(t, &actions_model.ActionSecureFile{Name: "quota.bin"})
		})

		t.Run("permissions", func(t *testing.T) {
			// repository: its owner (or a site admin) manages them; a writer or a reader of the repository doesn't
			_, err := db.GetEngine(db.DefaultContext).Insert(&repo_model.Collaboration{RepoID: repo.ID, UserID: 4, Mode: perm.AccessModeWrite})
			require.NoError(t, err)
			_, err = db.GetEngine(db.DefaultContext).Insert(&repo_model.Collaboration{RepoID: repo.ID, UserID: 5, Mode: perm.AccessModeRead})
			require.NoError(t, err)
			require.NoError(t, access_model.RecalculateAccesses(db.DefaultContext, repo))
			defer func() {
				_, err := db.GetEngine(db.DefaultContext).Where("repo_id = ?", repo.ID).Delete(new(repo_model.Collaboration))
				require.NoError(t, err)
				require.NoError(t, access_model.RecalculateAccesses(db.DefaultContext, repo))
			}()
			scopes := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization}
			admin := getUserToken(t, "user1", scopes...)
			writer := getUserToken(t, "user4", scopes...)
			reader := getUserToken(t, "user5", scopes...)
			for _, url := range []string{repoURL, orgURL} {
				MakeRequest(t, NewRequest(t, "GET", url).AddTokenAuth(admin), http.StatusOK)
				upload(t, url+"/perm.txt", admin, []byte("admin"), "", http.StatusCreated)
				MakeRequest(t, NewRequest(t, "DELETE", url+"/perm.txt").AddTokenAuth(admin), http.StatusNoContent)
				for who, tok := range map[string]string{"writer": writer, "reader": reader} {
					assert.Equal(t, http.StatusForbidden, MakeRequest(t, NewRequest(t, "GET", url).AddTokenAuth(tok), NoExpectedStatus).Code, who)
					assert.Equal(t, http.StatusForbidden, MakeRequest(t, NewRequest(t, "GET", url+"/cert.p12").AddTokenAuth(tok), NoExpectedStatus).Code, who)
					upload(t, url+"/perm.txt", tok, []byte("x"), "", http.StatusForbidden)
					assert.Equal(t, http.StatusForbidden, MakeRequest(t, NewRequest(t, "DELETE", url+"/cert.p12").AddTokenAuth(tok), NoExpectedStatus).Code, who)
				}
			}
			for _, link := range []string{"/" + repo.FullName() + "/settings/actions/secure_files", "/org/org3/settings/actions/secure_files"} {
				loginUser(t, "user1").MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)
				for _, who := range []string{"user4", "user5"} {
					session := loginUser(t, who)
					session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
					webUpload(t, session, link, "perm.txt", "x")
					session.MakeRequest(t, NewRequest(t, "POST", link+"/cert.p12/delete"), http.StatusNotFound)
				}
			}
			unittest.AssertNotExistsBean(t, &actions_model.ActionSecureFile{Name: "perm.txt"})
			unittest.AssertExistsAndLoadBean(t, &actions_model.ActionSecureFile{RepoID: repo.ID, Name: "cert.p12"})
		})

		t.Run("credentials", func(t *testing.T) {
			scopes := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization}
			// organization files apply to every repository of the organization: only an organization-wide credential
			// held by the user manages them
			for who, tok := range map[string]string{
				"public-only":     getUserToken(t, user2.Name, append(scopes, auth_model.AccessTokenScopePublicOnly)...),
				"repo-restricted": createFineGrainedRepoAccessToken(t, user2.Name, scopes, []int64{repo.ID}),
				"OAuth2 grant":    createOAuth2Token(t, loginUser(t, user2.Name), scopes),
			} {
				MakeRequest(t, NewRequest(t, "GET", orgURL).AddTokenAuth(tok), NoExpectedStatus)
				assert.Equal(t, http.StatusForbidden, MakeRequest(t, NewRequest(t, "GET", orgURL).AddTokenAuth(tok), NoExpectedStatus).Code, who)
				upload(t, orgURL+"/stolen", tok, []byte("x"), "", http.StatusForbidden)
			}
			// the repository's files: no credential another party holds for the user
			for who, tok := range map[string]string{
				"public-only":  getUserToken(t, user2.Name, append(scopes, auth_model.AccessTokenScopePublicOnly)...),
				"OAuth2 grant": createOAuth2Token(t, loginUser(t, user2.Name), scopes),
			} {
				assert.Equal(t, http.StatusForbidden, MakeRequest(t, NewRequest(t, "GET", repoURL).AddTokenAuth(tok), NoExpectedStatus).Code, who)
				upload(t, repoURL+"/stolen", tok, []byte("x"), "", http.StatusForbidden)
				assert.Equal(t, http.StatusForbidden, MakeRequest(t, NewRequest(t, "DELETE", repoURL+"/cert.p12").AddTokenAuth(tok), NoExpectedStatus).Code, who)
			}
			// a token restricted to another repository doesn't reach this one
			other := createFineGrainedRepoAccessToken(t, user2.Name, scopes, []int64{1})
			upload(t, repoURL+"/stolen", other, []byte("x"), "", http.StatusForbidden)
			unittest.AssertNotExistsBean(t, &actions_model.ActionSecureFile{Name: "stolen"})
		})

		t.Run("archived", func(t *testing.T) {
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET is_archived = ? WHERE id = ?", true, repo.ID)
			require.NoError(t, err)
			defer func() {
				_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET is_archived = ? WHERE id = ?", false, repo.ID)
				require.NoError(t, err)
			}()
			upload(t, repoURL+"/cert.p12", token, []byte("changed"), "", http.StatusLocked)
			MakeRequest(t, NewRequest(t, "DELETE", repoURL+"/cert.p12").AddTokenAuth(token), http.StatusLocked)
			MakeRequest(t, NewRequest(t, "GET", repoURL+"/cert.p12").AddTokenAuth(token), http.StatusOK)
			session := loginUser(t, user2.Name)
			link := "/" + repo.FullName() + "/settings/actions/secure_files"
			session.MakeRequest(t, NewRequest(t, "POST", link), http.StatusNotFound)
			session.MakeRequest(t, NewRequest(t, "POST", link+"/cert.p12/delete"), http.StatusNotFound)
			assert.EqualValues(t, len(repoCert), unittest.AssertExistsAndLoadBean(t, &actions_model.ActionSecureFile{RepoID: repo.ID, Name: "cert.p12"}).Size)
		})

		gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		workflow, err := actions_service.GetWorkflowFromCommit(gitRepo, "main", "dispatch.yml")
		require.NoError(t, err)
		runner := newMockRunner()
		resp := MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/repos/%s/actions/runners/registration-token", repo.FullName())).AddTokenAuth(token), http.StatusOK)
		var registration struct {
			Token string `json:"token"`
		}
		DecodeJSON(t, resp, &registration)
		runner.doRegister(t, "secure-files-runner", registration.Token, []string{"secure-files"})
		removeRegistrationTokenOnCleanup(t, registration.Token)
		_, _, err = workflow.Dispatch(db.DefaultContext, func(string) string { return "" }, repo, user2)
		require.NoError(t, err)
		sinceTask := auditSinceID(t)
		task := runner.fetchTask(t)
		jobToken := task.Secrets["FORGEJO_TOKEN"]

		t.Run("masks", func(t *testing.T) {
			var masked []string
			for k, v := range task.Secrets {
				if strings.HasPrefix(k, actions_model.SecureFileMaskPrefix) {
					masked = append(masked, v)
				}
			}
			// the text files are masked like secrets, without their trailing line break; binary files are not, nor is
			// the organization's file the repository's shadows
			assert.ElementsMatch(t, []string{strings.TrimSuffix(kubeconfig, "\n"), repoShadow}, masked)

			// the job can read them from the secrets context: it is recorded
			entries := auditActions(t, sinceTask, "repo.actions_secure_file.masked")
			require.Len(t, entries, 1)
			data := auditData(t, entries[0])
			assert.InDelta(t, task.Id, data["task_id"], 0)
			assert.Len(t, data["file_ids"], 2)
		})

		download := func(t *testing.T, name, tok string, status int) []byte {
			t.Helper()
			req := NewRequest(t, "GET", "/api/v1/actions/secure_files/"+name)
			if tok != "" {
				req.AddTokenAuth(tok)
			}
			return MakeRequest(t, req, status).Body.Bytes()
		}

		t.Run("download", func(t *testing.T) {
			audit_model.ResetActivity()
			since := auditSinceID(t)
			assert.Equal(t, repoCert, download(t, "cert.p12", jobToken, http.StatusOK), "the repository's file wins")
			assert.Equal(t, kubeconfig, string(download(t, "kube.conf", jobToken, http.StatusOK)))
			download(t, "missing", jobToken, http.StatusNotFound)
			download(t, "cert.p12", token, http.StatusForbidden)
			download(t, "cert.p12", "", http.StatusForbidden)

			// more downloads of the same file in the same minute are aggregated, not one entry each
			download(t, "cert.p12", jobToken, http.StatusOK)
			download(t, "cert.p12", jobToken, http.StatusOK)
			download(t, "cert.p12", jobToken, http.StatusOK)
			download(t, "kube.conf", jobToken, http.StatusOK)
			entries := auditActions(t, since, "repo.actions_secure_file.downloaded")
			require.Len(t, entries, 1)
			data := auditData(t, entries[0])
			assert.Equal(t, "cert.p12", data["name"])
			assert.InDelta(t, task.Id, data["task_id"], 0)
			assert.Len(t, auditActions(t, since, "org.actions_secure_file.downloaded"), 1)
			audit_model.FlushAggregated(t.Context(), true)
			aggregated := auditActions(t, since, "repo.actions_secure_file.downloaded.aggregated")
			require.Len(t, aggregated, 1)
			assert.EqualValues(t, 3, auditData(t, aggregated[0])["count"])
			aggregated = auditActions(t, since, "org.actions_secure_file.downloaded.aggregated")
			require.Len(t, aggregated, 1)
			assert.EqualValues(t, 1, auditData(t, aggregated[0])["count"])
			assert.NotZero(t, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionSecureFile{RepoID: repo.ID, Name: "cert.p12"}).LastUsedUnix)

			// the job token can't manage secure files
			MakeRequest(t, NewRequest(t, "GET", repoURL).AddTokenAuth(jobToken), http.StatusForbidden)
			assert.Equal(t, repoShadow, string(download(t, "shadow.txt", jobToken, http.StatusOK)))

			// a job of a pull request from a fork gets none
			func() {
				job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task.Id}).JobID})
				_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET is_fork_pull_request = ? WHERE id = ?", true, job.RunID)
				require.NoError(t, err)
				defer func() {
					_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET is_fork_pull_request = ? WHERE repo_id = ?", false, repo.ID)
					require.NoError(t, err)
				}()
				download(t, "cert.p12", jobToken, http.StatusForbidden)
			}()

			// a `permissions:` block must grant secure-files (the stored token permissions, as CreateTaskForRunner
			// writes them for each block)
			for _, tc := range []struct {
				name   string
				perms  actions_model.TokenPermissions
				status int
			}{
				{"secure-files read", actions_model.TokenPermissions{actions_model.TokenSecureFiles: perm.AccessModeRead}, http.StatusOK},
				{"block without secure-files", actions_model.TokenPermissions{unit_model.TypeCode: perm.AccessModeWrite}, http.StatusForbidden},
				{"secure-files none", actions_model.TokenPermissions{}, http.StatusForbidden},
			} {
				func() {
					_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_task SET token_permissions = ? WHERE id = ?", tc.perms.Encode(), task.Id)
					require.NoError(t, err)
					defer func() {
						_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_task SET token_permissions = '' WHERE id = ?", task.Id)
						require.NoError(t, err)
					}()
					download(t, "cert.p12", jobToken, tc.status)
				}()
			}

			// nor does a job of a reusable workflow
			func() {
				stored := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task.Id})
				job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: stored.JobID})
				payload := job.WorkflowPayload
				single, err := job.DecodeWorkflowPayload()
				require.NoError(t, err)
				single.Metadata.WorkflowCallParent = "caller"
				inner, err := single.Marshal()
				require.NoError(t, err)
				_, err = db.GetEngine(db.DefaultContext).ID(job.ID).Cols("workflow_payload").Update(&actions_model.ActionRunJob{WorkflowPayload: inner})
				require.NoError(t, err)
				defer func() {
					_, err := db.GetEngine(db.DefaultContext).ID(job.ID).Cols("workflow_payload").Update(&actions_model.ActionRunJob{WorkflowPayload: payload})
					require.NoError(t, err)
				}()
				download(t, "cert.p12", jobToken, http.StatusForbidden)
			}()

			// nor a job of an organization that turned Actions off
			func() {
				off := &repo_model.OrgUnit{OrgID: org3.ID, Type: unit_model.TypeActions, Disabled: true}
				require.NoError(t, db.Insert(db.DefaultContext, off))
				defer unittest.AssertSuccessfulDelete(t, off)
				// the job token stops authenticating (ActionTask.ActionsAvailable)
				download(t, "cert.p12", jobToken, http.StatusUnauthorized)
				MakeRequest(t, NewRequest(t, "GET", orgURL).AddTokenAuth(token), http.StatusNotFound)
			}()
			download(t, "cert.p12", jobToken, http.StatusOK)
		})

		t.Run("done task", func(t *testing.T) {
			runner.succeedAtTask(t, task)
			// the job token stops working when the task is done (and the download checks it again)
			download(t, "cert.p12", jobToken, http.StatusUnauthorized)
		})

		t.Run("web", func(t *testing.T) {
			session := loginUser(t, user2.Name)
			for _, link := range []string{"/" + repo.FullName() + "/settings/actions/secure_files", "/org/org3/settings/actions/secure_files"} {
				body := &bytes.Buffer{}
				w := multipart.NewWriter(body)
				require.NoError(t, w.WriteField("name", "web.jks"))
				require.NoError(t, w.WriteField("description", "from the web"))
				part, err := w.CreateFormFile("file", "keystore.jks")
				require.NoError(t, err)
				_, err = part.Write([]byte("web-keystore-content"))
				require.NoError(t, err)
				require.NoError(t, w.Close())
				req := NewRequestWithBody(t, "POST", link, body)
				req.Header.Add("Content-Type", w.FormDataContentType())
				session.MakeRequest(t, req, http.StatusSeeOther)

				page := session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String()
				assert.Contains(t, page, "web.jks")
				assert.Contains(t, page, "from the web")
				assert.NotContains(t, page, "web-keystore-content")

				session.MakeRequest(t, NewRequest(t, "POST", link+"/web.jks/delete"), http.StatusOK)
				session.MakeRequest(t, NewRequest(t, "POST", link+"/web.jks/delete"), http.StatusNotFound)
			}
			// users have no secure files
			session.MakeRequest(t, NewRequest(t, "GET", "/user/settings/actions/secure_files"), http.StatusNotFound)
			// someone who doesn't administer the repository
			loginUser(t, "user5").MakeRequest(t, NewRequest(t, "GET", "/"+repo.FullName()+"/settings/actions/secure_files"), http.StatusNotFound)
		})

		t.Run("delete", func(t *testing.T) {
			since := auditSinceID(t)
			MakeRequest(t, NewRequest(t, "DELETE", repoURL+"/cert.p12").AddTokenAuth(token), http.StatusNoContent)
			MakeRequest(t, NewRequest(t, "DELETE", repoURL+"/cert.p12").AddTokenAuth(token), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "DELETE", orgURL+"/kube.conf").AddTokenAuth(token), http.StatusNoContent)
			assert.Len(t, auditActions(t, since, "repo.actions_secure_file.deleted"), 1)
			assert.Len(t, auditActions(t, since, "org.actions_secure_file.deleted"), 1)
			unittest.AssertNotExistsBean(t, &actions_model.ActionSecureFile{RepoID: repo.ID, Name: "cert.p12"})
		})
	})
}
