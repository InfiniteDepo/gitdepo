// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/modules/git"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

func TestGitOperationLimit(t *testing.T) {
	defer test.MockVariableValue(&setting.Git.MaxConcurrentOperations, 1)()
	defer test.MockVariableValue(&setting.Git.OperationQueueTimeout, 100*time.Millisecond)()

	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		uploadPackAs := func(user string) *http.Response {
			req, err := http.NewRequest("POST", u.String()+"user2/repo1.git/git-upload-pack", bytes.NewBufferString("0000"))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
			if user != "" {
				req.SetBasicAuth(user, userPassword)
			}
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			resp.Body.Close()
			return resp
		}
		uploadPack := func() *http.Response { return uploadPackAs("") }

		pub, priv, err := util.GenerateSSHKeypair()
		require.NoError(t, err)
		_, err = asymkey_model.AddPublicKey(audit_model.WithSystem(t.Context(), "test"), 2, "operation-limit", string(pub), 0, 0)
		require.NoError(t, err)
		signer, err := gossh.ParsePrivateKey(priv)
		require.NoError(t, err)
		sshClient := func(t *testing.T) *gossh.Client {
			client, err := gossh.Dial("tcp", net.JoinHostPort(setting.SSH.ListenHost, strconv.Itoa(setting.SSH.ListenPort)), &gossh.ClientConfig{
				User:            "git",
				Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
				HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			})
			require.NoError(t, err)
			t.Cleanup(func() { client.Close() })
			return client
		}

		t.Run("HTTP", func(t *testing.T) {
			release, err := git.AcquireOperation(t.Context(), "test")
			require.NoError(t, err)
			resp := uploadPack()
			release()
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			assert.Equal(t, strconv.Itoa(git.OperationRetryAfter), resp.Header.Get("Retry-After"))

			assert.Equal(t, http.StatusOK, uploadPack().StatusCode)
		})

		t.Run("HTTP clone shows the message", func(t *testing.T) {
			release, err := git.AcquireOperation(t.Context(), "test")
			require.NoError(t, err)
			defer release()
			// git shows the text of a refusal only at the ref advertisement, so that's where the limit must answer
			out, err := exec.Command(git.GitExecutable, "clone", u.String()+"user2/repo1.git", t.TempDir()).CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), "remote: The server is busy, please try again in a moment.")
		})

		t.Run("SSH", func(t *testing.T) {
			release, err := git.AcquireOperation(t.Context(), "test")
			require.NoError(t, err)
			_, extra := private.ServOperationSlot(t.Context(), "user:2")
			release()
			assert.Equal(t, http.StatusServiceUnavailable, extra.StatusCode)
			assert.Contains(t, extra.UserMsg, "busy")

			// serv holds the slot until it closes the connection
			release, extra = private.ServOperationSlot(t.Context(), "user:2")
			require.NoError(t, extra.Error)
			_, err = git.AcquireOperation(t.Context(), "test")
			require.ErrorIs(t, err, git.ErrServerBusy)
			release()
			assert.Eventually(t, func() bool {
				release, err := git.AcquireOperation(db.DefaultContext, "test")
				if err != nil {
					return false
				}
				release()
				return true
			}, 5*time.Second, 50*time.Millisecond)
		})

		t.Run("SSH clone", func(t *testing.T) {
			client := sshClient(t)

			uploadPack := func() (stdout, stderr string, err error) {
				session, err := client.NewSession()
				require.NoError(t, err)
				defer session.Close()
				var out, errOut bytes.Buffer
				session.Stdin = strings.NewReader("0000") // flush: the client wants nothing
				session.Stdout, session.Stderr = &out, &errOut
				err = session.Run("git-upload-pack 'user2/repo1.git'")
				return out.String(), errOut.String(), err
			}

			release, err := git.AcquireOperation(t.Context(), "test")
			require.NoError(t, err)
			_, stderr, err := uploadPack()
			release()
			var exitErr *gossh.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Contains(t, stderr, "The server is busy, please try again in a moment.")

			stdout, stderr, err := uploadPack()
			require.NoError(t, err, stderr)
			assert.Contains(t, stdout, "refs/heads/master")
		})

		t.Run("one user can't take every slot", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Git.MaxConcurrentOperations, 4)() // one per holder
			defer test.MockVariableValue(&setting.Git.OperationQueueTimeout, time.Second)()

			// user2 opens an SSH upload-pack and never sends its wants
			session, err := sshClient(t).NewSession()
			require.NoError(t, err)
			defer session.Close()
			stdin, err := session.StdinPipe()
			require.NoError(t, err)
			defer stdin.Close()
			require.NoError(t, session.Start("git-upload-pack 'user2/repo1.git'"))
			require.Eventually(t, func() bool { return git.OperationsInFlight.Load() == 1 }, 10*time.Second, 20*time.Millisecond)

			assert.Equal(t, http.StatusServiceUnavailable, uploadPackAs("user2").StatusCode, "user2 is at its cap, over SSH and HTTP alike")
			assert.Equal(t, http.StatusOK, uploadPackAs("user4").StatusCode, "another user still clones")
			assert.Equal(t, http.StatusOK, uploadPack().StatusCode, "so does an anonymous client")

			stdin.Close()
			session.Close()
			require.Eventually(t, func() bool { return git.OperationsInFlight.Load() == 0 }, 10*time.Second, 20*time.Millisecond)
			assert.Equal(t, http.StatusOK, uploadPackAs("user2").StatusCode)
		})
	})
}
