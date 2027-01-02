// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.org/modules/gitblob"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStateStorage serves one container's state blob with ETags, as blob storage does.
type fakeStateStorage struct {
	mu    sync.Mutex
	state []byte
	etag  int
	puts  atomic.Int64
}

func (f *fakeStateStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	etag := `"` + strconv.Itoa(f.etag) + `"`
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Length", strconv.Itoa(len(f.state)))
		_, _ = w.Write(f.state)
	case http.MethodPut:
		f.puts.Add(1)
		if m := r.Header.Get("If-Match"); m != "" && m != etag {
			w.Header().Set("x-ms-error-code", "ConditionNotMet")
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		f.state, _ = io.ReadAll(r.Body)
		f.etag++
		w.Header().Set("ETag", `"`+strconv.Itoa(f.etag)+`"`)
		w.WriteHeader(http.StatusCreated)
	}
}

func (f *fakeStateStorage) head(t *testing.T) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var st struct{ Head string }
	require.NoError(t, json.Unmarshal(f.state, &st))
	return st.Head
}

// A head change goes through a Git pod with blobs, with a token for it alone, and is stored once SetHead returns.
func TestSetHead(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	defer test.MockVariableValue(&setHeadRetryDelay, 10*time.Millisecond)()
	storage := &fakeStateStorage{state: []byte(`{"head":"refs/heads/main","refs":{}}`)}
	storageSrv := httptest.NewServer(storage)
	defer storageSrv.Close()
	containerURL := storageSrv.URL + "/c?sig=secret"
	defer test.MockVariableValue(&BlobContainer, func(context.Context, string, string) (string, error) { return containerURL, nil })()

	var podRequests atomic.Int64
	handler := Handler("p-1", gitblob.NewStore(1<<30))
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		podRequests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer pod.Close()
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()

	require.NoError(t, SetHead(t.Context(), "p-1", "7.git", "next"))
	assert.Equal(t, "refs/heads/next", storage.head(t))
	puts := storage.puts.Load()
	require.NoError(t, SetHead(t.Context(), "p-1", "7.git", "next"))
	assert.Equal(t, puts, storage.puts.Load(), "the same head again changes nothing")

	unchanged := func(t *testing.T) {
		t.Helper()
		assert.Equal(t, "refs/heads/next", storage.head(t))
		assert.Equal(t, puts, storage.puts.Load())
	}
	// send posts to path of the pod with a token for service, share and tokenFolder, on folder, with the variables
	send := func(path, service, share, tokenFolder, folder, encoded string) int {
		token, err := NewToken(share, tokenFolder, service, encoded, time.Now())
		require.NoError(t, err)
		return sendToken(t, pod.URL+path+"?service=upload-pack&folder="+folder, token, encoded)
	}
	vars := func(branch string) string {
		return url.Values{blobContainerVar: {containerURL}, headVar: {branch}}.Encode()
	}

	t.Run("bad name", func(t *testing.T) {
		before := podRequests.Load()
		for _, name := range []string{"-f", "a\nb", "../x", "refs/heads/x", "HEAD", ""} {
			require.Error(t, SetHead(t.Context(), "p-1", "7.git", name), "%q", name)
			assert.Equal(t, http.StatusBadRequest, send("/head", headTokenService, "p-1", "7.git", "7.git", vars(name)), "%q", name)
		}
		assert.Equal(t, http.StatusBadRequest, send("/head", headTokenService, "p-1", "7.git", "7.git", vars("a")+"&"+headVar+"=b"), "two names")
		assert.Equal(t, http.StatusBadRequest, send("/head", headTokenService, "p-1", "7.git", "7.git", url.Values{headVar: {"a"}}.Encode()), "no container")
		assert.Equal(t, before+8, podRequests.Load(), "the main instance sends none")
		unchanged(t)
	})
	t.Run("token for another operation, repository or share", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, send("/head", "upload-pack", "p-1", "7.git", "7.git", vars("other")), "a git token")
		assert.Equal(t, http.StatusUnauthorized, send("/head", "ssh-receive-pack", "p-1", "7.git", "7.git", vars("other")), "an SSH token")
		op := Op{Name: OpBundle, Commit: strings.Repeat("a", 40)}
		opToken, err := NewOpToken("p-1", "7.git", op, time.Now())
		require.NoError(t, err)
		assert.Equal(t, http.StatusUnauthorized, sendToken(t, pod.URL+"/head?folder=7.git", opToken, vars("other")), "an operation's token")
		assert.Equal(t, http.StatusUnauthorized, send("/head", headTokenService, "p-1", "8.git", "7.git", vars("other")), "another repository")
		assert.Equal(t, http.StatusUnauthorized, send("/head", headTokenService, "p-2", "7.git", "7.git", vars("other")), "another share")
		// and the other way round: its token runs no git
		assert.Equal(t, http.StatusUnauthorized, send("/git", headTokenService, "p-1", "7.git", "7.git", url.Values{blobContainerVar: {containerURL}}.Encode()))
		assert.Equal(t, http.StatusUnauthorized, send("/ssh", headTokenService, "p-1", "7.git", "7.git", url.Values{blobContainerVar: {containerURL}}.Encode()))
		unchanged(t)
	})
	t.Run("token used twice", func(t *testing.T) {
		token, err := NewToken("p-1", "7.git", headTokenService, vars("twice"), time.Now())
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, sendToken(t, pod.URL+"/head?folder=7.git", token, vars("twice")))
		assert.Equal(t, "refs/heads/twice", storage.head(t))
		require.NoError(t, SetHead(t.Context(), "p-1", "7.git", "next"))
		puts = storage.puts.Load()
		assert.Equal(t, http.StatusUnauthorized, sendToken(t, pod.URL+"/head?folder=7.git", token, vars("twice")))
		unchanged(t)
	})
	t.Run("pod without blobs", func(t *testing.T) {
		plain := httptest.NewServer(Handler("p-1", nil))
		defer plain.Close()
		defer test.MockVariableValue(&Address, func(string) string { return plain.URL })()
		err := SetHead(t.Context(), "p-1", "7.git", "other")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "sig=")
		unchanged(t)
	})
	t.Run("storage fails", func(t *testing.T) {
		broken := httptest.NewServer(http.NotFoundHandler())
		defer broken.Close()
		defer test.MockVariableValue(&BlobContainer, func(context.Context, string, string) (string, error) { return broken.URL + "/c?sig=secret", nil })()
		err := SetHead(t.Context(), "p-1", "7.git", "other")
		require.ErrorIs(t, err, ErrUnavailable)
		assert.NotContains(t, err.Error(), "sig=")
		assert.NotContains(t, err.Error(), broken.URL)
		unchanged(t)
	})
}

func sendToken(t *testing.T, target, token, encoded string) int {
	req, err := http.NewRequest(http.MethodPost, target, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(envHeader, encoded)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}
