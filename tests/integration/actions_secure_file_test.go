// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"fmt"
	"mime/multipart"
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

		// a binary file must not be mistaken for text
		repoCert := []byte("repo-cert\x00\x01\x02-content")
		orgCert := []byte("org-cert\x00-content")
		kubeconfig := "apiVersion: v1\nclusters:\n- cluster-secret-value-ABCDEFGH\n"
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
			upload(t, orgURL+"/kube.conf", token, []byte(kubeconfig), "", http.StatusCreated)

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

			assert.Len(t, auditActions(t, since, "repo.actions_secure_file.created"), 1)
			assert.Len(t, auditActions(t, since, "repo.actions_secure_file.updated"), 2)
			created := auditActions(t, since, "org.actions_secure_file.created")
			require.Len(t, created, 2)
			assert.Equal(t, map[string]any{"name": "cert.p12", "size": float64(len(orgCert))}, auditData(t, created[0]))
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
		task := runner.fetchTask(t)
		jobToken := task.Secrets["FORGEJO_TOKEN"]

		t.Run("masks", func(t *testing.T) {
			var masked []string
			for k, v := range task.Secrets {
				if strings.HasPrefix(k, actions_model.SecureFileMaskPrefix) {
					masked = append(masked, v)
				}
			}
			// the text file is masked like a secret, without its trailing line break; binary files are not
			assert.Equal(t, []string{strings.TrimSuffix(kubeconfig, "\n")}, masked)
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
			since := auditSinceID(t)
			assert.Equal(t, repoCert, download(t, "cert.p12", jobToken, http.StatusOK), "the repository's file wins")
			assert.Equal(t, kubeconfig, string(download(t, "kube.conf", jobToken, http.StatusOK)))
			download(t, "missing", jobToken, http.StatusNotFound)
			download(t, "cert.p12", token, http.StatusForbidden)
			download(t, "cert.p12", "", http.StatusForbidden)

			entries := auditActions(t, since, "repo.actions_secure_file.downloaded")
			require.Len(t, entries, 1)
			data := auditData(t, entries[0])
			assert.Equal(t, "cert.p12", data["name"])
			assert.InDelta(t, task.Id, data["task_id"], 0)
			assert.Len(t, auditActions(t, since, "org.actions_secure_file.downloaded"), 1)
			assert.NotZero(t, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionSecureFile{RepoID: repo.ID, Name: "cert.p12"}).LastUsedUnix)

			// the job token can't manage secure files
			MakeRequest(t, NewRequest(t, "GET", repoURL).AddTokenAuth(jobToken), http.StatusForbidden)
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
			unittest.AssertNotExistsBean(t, &actions_model.ActionSecureFile{RepoID: repo.ID})
		})
	})
}
