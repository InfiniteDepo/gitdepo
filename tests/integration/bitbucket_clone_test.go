// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/lfs"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/ssh"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// TestBitbucketClonePaths clones repositories imported from Bitbucket over Bitbucket's HTTPS clone path and over the
// Bitbucket SSH listener, with a known_hosts file of the host keys imported from the Bitbucket server.
// user2/repo1 is public, user2/repo2 private; user5 can read neither's code beyond what the public one shows.
func TestBitbucketClonePaths(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		ctx := t.Context()
		require.NoError(t, db.Insert(ctx, &repo_model.BitbucketOrigin{RepoID: 1, ProjectKey: "WEB", Slug: "site", Server: "https://bb.example.com"}))
		require.NoError(t, db.Insert(ctx, &repo_model.BitbucketOrigin{RepoID: 2, ProjectKey: "PAY", Slug: "api", Server: "https://bb.example.com"}))
		token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)

		t.Run("HTTPS", func(t *testing.T) {
			withToken := *u
			withToken.User = url.UserPassword("user2", token)
			for _, path := range []string{"/scm/PAY/api.git", "/scm/pay/api.git", "/scm/Pay/api"} {
				clone := withToken
				clone.Path = path
				t.Run(path, cloneHas(&clone, "test.xml"))
			}
			anonymous := *u
			anonymous.Path = "/scm/web/site.git"
			t.Run("public repository without credentials", cloneHas(&anonymous, "README.md"))

			for _, path := range []string{"/scm/pay/web.git", "/scm/ops/api.git"} {
				clone := withToken
				clone.Path = path
				t.Run("unknown "+path, doGitCloneFail(&clone))
			}
		})

		t.Run("HTTPS answers", func(t *testing.T) {
			// a private repository answers like a missing path, to anonymous requests and to users who can't see it
			for _, path := range []string{"/scm/PAY/api.git/info/refs", "/scm/PAY/none.git/info/refs"} {
				MakeRequest(t, NewRequest(t, "GET", path+"?service=git-upload-pack"), http.StatusUnauthorized)
				req := NewRequest(t, "GET", path+"?service=git-upload-pack").AddTokenAuth(getUserToken(t, "user5", auth_model.AccessTokenScopeReadRepository))
				MakeRequest(t, req, http.StatusNotFound)
			}
			req := NewRequest(t, "GET", "/scm/PAY/api.git/info/refs?service=git-upload-pack").AddTokenAuth(token)
			MakeRequest(t, req, http.StatusOK)
			// an inactive owner is not told before the repository is known to be visible
			_, err := db.Exec(ctx, "UPDATE `user` SET is_active = ? WHERE id = 2", false)
			require.NoError(t, err)
			MakeRequest(t, NewRequest(t, "GET", "/scm/PAY/api.git/info/refs?service=git-upload-pack"), http.StatusUnauthorized)
			_, err = db.Exec(ctx, "UPDATE `user` SET is_active = ? WHERE id = 2", true)
			require.NoError(t, err)

			// never a push that creates a repository
			req = NewRequest(t, "GET", "/scm/PAY/new.git/info/refs?service=git-receive-pack").AddTokenAuth(token)
			MakeRequest(t, req, http.StatusNotFound)
		})

		t.Run("LFS links point at the repository", func(t *testing.T) {
			req := NewRequestWithJSON(t, "POST", "/scm/PAY/api.git/info/lfs/objects/batch", &lfs.BatchRequest{
				Operation: "upload",
				Objects:   []lfs.Pointer{{Oid: strings.Repeat("a", 64), Size: 5}},
			}).AddBasicAuth("user2")
			req.Header.Set("Accept", lfs.AcceptHeader)
			req.Header.Set("Content-Type", lfs.MediaType)
			resp := MakeRequest(t, req, http.StatusOK)
			var batch lfs.BatchResponse
			DecodeJSON(t, resp, &batch)
			require.Len(t, batch.Objects, 1)
			require.NotNil(t, batch.Objects[0].Actions["upload"])
			assert.Equal(t, setting.AppURL+"user2/repo2.git/info/lfs/objects/"+strings.Repeat("a", 64)+"/5", batch.Objects[0].Actions["upload"].Href)

			req = NewRequestWithJSON(t, "POST", "/scm/PAY/api.git/info/lfs/objects/batch", &lfs.BatchRequest{Operation: "download"})
			req.Header.Set("Accept", lfs.AcceptHeader)
			req.Header.Set("Content-Type", lfs.MediaType)
			MakeRequest(t, req, http.StatusUnauthorized)
		})

		t.Run("SSH", func(t *testing.T) {
			// Bitbucket's ssh-server-keys.pem
			rsaKey, err := rsa.GenerateKey(rand.Reader, 3072)
			require.NoError(t, err)
			ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(t, err)
			ecBlock, err := gossh.MarshalPrivateKey(ecKey, "")
			require.NoError(t, err)
			keysFile := filepath.Join(t.TempDir(), "ssh-server-keys.pem")
			require.NoError(t, os.WriteFile(keysFile, append(
				pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}),
				pem.EncodeToMemory(ecBlock)...,
			), 0o600))
			t.Cleanup(func() { require.NoError(t, util.RemoveAll(setting.SSHBitbucket.HostKeysPath)) })

			auditBefore := auditSinceID(t)
			out, err := runMainApp("admin", "bitbucket-host-keys", "--file", keysFile, "--host", "127.0.0.1")
			require.NoError(t, err, out)
			assert.Contains(t, out, "Imported 2 host keys")
			_, err = runMainApp("admin", "bitbucket-host-keys", "--file", keysFile, "--host", "127.0.0.1")
			require.Error(t, err, "the imported keys are never replaced without --replace")
			entry := auditOne(t, auditBefore, "admin.ssh_host_keys.imported")
			assert.Equal(t, audit_model.ActorCLI, entry.ActorType)
			assert.Len(t, auditData(t, entry)["fingerprints"], 2)

			// the listener, on a free port instead of 7999, so that tests can run side by side
			l, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			port := l.Addr().(*net.TCPAddr).Port
			srv, err := ssh.NewBitbucketServer(setting.SSH.ServerCiphers, setting.SSH.ServerKeyExchanges, setting.SSH.ServerMACs, nil)
			require.NoError(t, err)
			go srv.Serve(l)
			defer srv.Close()

			// known_hosts from the lines the command printed
			var knownHosts strings.Builder
			for line := range strings.SplitSeq(out, "\n") {
				if rest, ok := strings.CutPrefix(line, "[127.0.0.1]:"+strconv.Itoa(setting.SSHBitbucket.ListenPort)+" "); ok {
					fmt.Fprintf(&knownHosts, "[127.0.0.1]:%d %s\n", port, rest)
				}
			}
			require.Equal(t, 2, strings.Count(knownHosts.String(), "\n"), out)
			knownHostsFile := filepath.Join(t.TempDir(), "known_hosts")
			require.NoError(t, os.WriteFile(knownHostsFile, []byte(knownHosts.String()), 0o600))

			withKeyFile(t, "bitbucket-key", func(keyFile string) {
				t.Run("CreateUserKey", doAPICreateUserKey(NewAPITestContext(t, "user2", "repo2", auth_model.AccessTokenScopeWriteUser), "bitbucket-key", keyFile))
				for _, algo := range []string{"rsa-sha2-512", "ecdsa-sha2-nistp256"} {
					t.Run(algo, func(t *testing.T) {
						t.Setenv("GIT_SSH_COMMAND", "ssh -o UserKnownHostsFile="+knownHostsFile+" -o StrictHostKeyChecking=yes -o HostKeyAlgorithms="+algo+" -o IdentitiesOnly=yes -i \""+keyFile+"\"")
						for _, path := range []string{"/pay/api.git", "/PAY/api.git", "/pay/api"} {
							clone := &url.URL{Scheme: "ssh", User: url.User("git"), Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Path: path}
							t.Run(path, cloneHas(clone, "test.xml"))
						}
					})
				}

				t.Setenv("GIT_SSH_COMMAND", "ssh -o UserKnownHostsFile="+knownHostsFile+" -o StrictHostKeyChecking=yes -o IdentitiesOnly=yes -i \""+keyFile+"\"")
				host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
				t.Run("unknown path", doGitCloneFail(&url.URL{Scheme: "ssh", User: url.User("git"), Host: host, Path: "/pay/web.git"}))
				t.Run("gitdepo path", doGitCloneFail(&url.URL{Scheme: "ssh", User: url.User("git"), Host: host, Path: "/user2/repo2.git"}))

				t.Run("push", func(t *testing.T) {
					dir := t.TempDir()
					clone := &url.URL{Scheme: "ssh", User: url.User("git"), Host: host, Path: "/pay/api.git"}
					require.NoError(t, git.Clone(t.Context(), clone.String(), dir, git.CloneRepoOptions{}))
					generateCommitWithNewData(t, 64, dir, "user2@example.com", "User Two", "bitbucket-")
					doGitPushTestRepository(dir, "origin", "HEAD:refs/heads/from-bitbucket")(t)
					gitRepo, err := git.OpenRepository(git.DefaultContext, repo_model.RepoPath("user2", "repo2"))
					require.NoError(t, err)
					defer gitRepo.Close()
					assert.True(t, gitRepo.IsBranchExist("from-bitbucket"))
				})
			})
		})
	})
}

// cloneHas clones u and checks that the clone has the file.
func cloneHas(u *url.URL, file string) func(*testing.T) {
	return func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, git.Clone(t.Context(), u.String(), dir, git.CloneRepoOptions{}))
		assert.FileExists(t, filepath.Join(dir, file))
	}
}
