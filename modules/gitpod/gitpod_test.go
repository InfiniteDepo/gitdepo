// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"forgejo.org/modules/gitblob"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func verify(token, share, folder, service, env string, now time.Time) error {
	_, _, err := VerifyToken(token, share, folder, service, env, now)
	return err
}

func TestTokenScope(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	now := time.Unix(1_800_000_000, 0)
	env := "GITEA_PUSHER_ID=2&GITEA_REPO_ID=10"
	token, err := NewToken("p-1", "10.git", "receive-pack", env, now)
	require.NoError(t, err)

	require.NoError(t, verify(token, "p-1", "10.git", "receive-pack", env, now))
	require.NoError(t, verify(token, "p-1", "10.git", "receive-pack", env, now.Add(TokenLifetime-time.Second)))

	t.Run("another project", func(t *testing.T) {
		require.Error(t, verify(token, "p-2", "10.git", "receive-pack", env, now))
		require.Error(t, verify(token, "p-1-o3", "10.git", "receive-pack", env, now))
	})
	t.Run("another repository or service", func(t *testing.T) {
		require.Error(t, verify(token, "p-1", "11.git", "receive-pack", env, now))
		require.Error(t, verify(token, "p-1", "10.wiki.git", "receive-pack", env, now))
		require.Error(t, verify(token, "p-1", "10.git", "upload-pack", env, now))
	})
	t.Run("another environment", func(t *testing.T) {
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", "GITEA_PUSHER_ID=1&GITEA_REPO_ID=10", now))
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", env+"&GITEA_IS_INTERNAL=true", now))
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", "", now))
	})
	t.Run("expired", func(t *testing.T) {
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", env, now.Add(TokenLifetime+clockSkew)))
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", env, now.Add(time.Hour)))
	})
	t.Run("issued in the future", func(t *testing.T) {
		require.NoError(t, verify(token, "p-1", "10.git", "receive-pack", env, now.Add(-3*time.Second)), "within the clock skew")
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", env, now.Add(-time.Minute)))
	})
	t.Run("another key", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("x", 32))()
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", env, now))
	})
	t.Run("no key", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.TokenKey, "")()
		require.Error(t, verify(token, "p-1", "10.git", "receive-pack", env, now))
		_, err := NewToken("p-1", "10.git", "receive-pack", env, now)
		require.Error(t, err)
	})
	t.Run("lives too long", func(t *testing.T) {
		key, err := signingKey("p-1")
		require.NoError(t, err)
		long, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{RegisteredClaims: jwt.RegisteredClaims{
			Audience: jwt.ClaimStrings{gitAudience}, Subject: "p-1", ID: "x",
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		}, Folder: "10.git", Service: "receive-pack", Env: envHash(env)}).SignedString(key)
		require.NoError(t, err)
		require.ErrorContains(t, verify(long, "p-1", "10.git", "receive-pack", env, now), "too long")
	})
	t.Run("other signing method", func(t *testing.T) {
		none, err := jwt.NewWithClaims(jwt.SigningMethodNone, claims{RegisteredClaims: jwt.RegisteredClaims{
			Audience: jwt.ClaimStrings{gitAudience}, Subject: "p-1", ID: "x",
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Second)),
		}, Folder: "10.git", Service: "receive-pack", Env: envHash(env)}).SignedString(jwt.UnsafeAllowNoneSignatureType)
		require.NoError(t, err)
		require.Error(t, verify(none, "p-1", "10.git", "receive-pack", env, now))
	})
}

// A Git pod has only its share's key: it can verify and sign its own share's tokens, and nothing it signs is good for
// another share.
func TestShareKey(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	now := time.Unix(1_800_000_000, 0)
	key1, err := ShareKey("p-1")
	require.NoError(t, err)
	key2, err := ShareKey("p-2")
	require.NoError(t, err)
	assert.NotEqual(t, key1, key2)
	fromMain, err := NewToken("p-1", "10.git", "upload-pack", "", now)
	require.NoError(t, err)

	pod := func() func() {
		r1 := test.MockVariableValue(&setting.GitPods.TokenKey, "")
		r2 := test.MockVariableValue(&setting.GitPods.ShareKey, key1)
		return func() { r2(); r1() }
	}
	reset := pod()
	require.NoError(t, verify(fromMain, "p-1", "10.git", "upload-pack", "", now), "the pod of p-1 takes the main instances' tokens")
	forged, err := NewToken("p-2", "10.git", "receive-pack", "", now)
	require.NoError(t, err)
	relay, err := NewRelayToken("p-2", now)
	require.NoError(t, err)
	reset()

	require.Error(t, verify(forged, "p-2", "10.git", "receive-pack", "", now), "a token for p-2 signed by p-1's pod")
	_, err = VerifyRelayToken(relay, now)
	require.Error(t, err, "a relay token for p-2 signed by p-1's pod")
}

func TestUsedTokens(t *testing.T) {
	u := &usedTokens{ids: map[string]time.Time{}}
	now := time.Unix(1_800_000_000, 0)
	exp := now.Add(TokenLifetime)
	assert.True(t, u.use("a", exp, now.Add(TokenLifetime/2)))
	assert.False(t, u.use("a", exp, exp.Add(clockSkew)), "a token is good for one request, until it expires")
	assert.True(t, u.use("b", exp.Add(time.Minute), now))
	u.use("c", exp.Add(time.Hour), exp.Add(clockSkew+time.Second))
	assert.Len(t, u.ids, 2, "IDs are forgotten once their token expired, not a lifetime after first use")
	assert.Contains(t, u.ids, "b")
}

func TestRelayToken(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
	defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})()
	now := time.Unix(1_800_000_000, 0)
	relay, err := NewRelayToken("p-1", now)
	require.NoError(t, err)

	share, err := VerifyRelayToken(relay, now)
	require.NoError(t, err)
	assert.Equal(t, "p-1", share)

	_, err = VerifyRelayToken(relay, now.Add(TokenLifetime+clockSkew))
	require.Error(t, err, "expired")

	// the two directions never take each other's tokens
	require.Error(t, verify(relay, "p-1", "", "", "", now))
	gitToken, err := NewToken("p-1", "10.git", "upload-pack", "", now)
	require.NoError(t, err)
	_, err = VerifyRelayToken(gitToken, now)
	require.Error(t, err)

	// only shares of the kinds routed to Git pods
	for _, other := range []string{"o-1-direct", "u-1", "", "x-1"} {
		token, err := NewRelayToken(other, now)
		require.NoError(t, err)
		_, err = VerifyRelayToken(token, now)
		require.Error(t, err, other)
	}
	defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareOrgDirect: true, setting.GitPodSharePersonal: true})()
	for _, share := range []string{"o-1-direct", "u-1"} {
		token, err := NewRelayToken(share, now)
		require.NoError(t, err)
		got, err := VerifyRelayToken(token, now)
		require.NoError(t, err, share)
		assert.Equal(t, share, got)
	}
	_, err = VerifyRelayToken(relay, now)
	require.Error(t, err, "project shares are no longer routed")
	defer test.MockVariableValue(&setting.GitPods.Enabled, false)()
	token, err := NewRelayToken("u-1", now)
	require.NoError(t, err)
	_, err = VerifyRelayToken(token, now)
	require.Error(t, err, "Git pods off")
}

func TestForwardedEnvOnly(t *testing.T) {
	// what Run sends: the hook variables, never configuration
	vars := url.Values{}
	for _, kv := range []string{"GITEA_REPO_ID=5", "GIT_PROTOCOL=version=2", "GITEA_CUSTOM=/tmp/x", "GITEA__SECURITY__SECRET_KEY=x", "GIT_CONFIG_COUNT=1", "PATH=/tmp"} {
		if k, v, ok := strings.Cut(kv, "="); ok && forwardedEnv[k] {
			vars.Set(k, v)
		}
	}
	assert.Equal(t, "GITEA_REPO_ID=5&GIT_PROTOCOL=version%3D2", vars.Encode())
}

func TestRouted(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})()
	assert.False(t, Routed("p-1"))
	defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
	assert.True(t, Routed("p-1"))
	assert.True(t, Routed("p-1-o2"))
	for _, share := range []string{"", "o-1-direct", "u-2"} {
		assert.False(t, Routed(share), share)
	}
	defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareOrgDirect: true, setting.GitPodSharePersonal: true})()
	assert.False(t, Routed("p-1"))
	assert.True(t, Routed("o-1-direct"))
	assert.True(t, Routed("u-2"))
}

func TestShareKind(t *testing.T) {
	for share, kind := range map[string]string{
		"p-1": setting.GitPodShareProject, "p-12-o3": setting.GitPodShareProject,
		"o-4-direct": setting.GitPodShareOrgDirect, "u-5": setting.GitPodSharePersonal,
		"": "", "u-" + strings.Repeat("9", 62): "", "p-" + strings.Repeat("1", 40) + "-o" + strings.Repeat("1", 20): "",
		"p-0": "", "p-1-x": "", "o-4": "", "o-4-direct-x": "", "u-": "", "u-05": "", "u-5-o1": "", "x-1": "",
	} {
		assert.Equal(t, kind, ShareKind(share), share)
	}
	// the longest share of every kind still gives a Service name of at most 63 characters
	defer test.MockVariableValue(&setting.GitPods.Instance, strings.Repeat("a", 16))()
	big := "9223372036854775807"
	for _, share := range []string{"p-" + big + "-o" + big, "o-" + big + "-direct", "u-" + big} {
		require.NotEmpty(t, ShareKind(share), share)
		assert.LessOrEqual(t, len(ServiceName(share)), 63, share)
	}
}

// The relay sends a hook's call to MAIN_URL under RelayPrefix with a relay token, and keeps an escaped "/" escaped.
func TestHookRelay(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.ShareKey, strings.Repeat("s", 32))()
	var got *http.Request
	main := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r }))
	defer main.Close()
	defer test.MockVariableValue(&setting.GitPods.MainURL, main.URL+"/sub/")()
	relay, err := HookRelay("p-1")
	require.NoError(t, err)
	pod := httptest.NewServer(relay)
	defer pod.Close()

	resp, err := http.Post(pod.URL+"/api/internal/hook/set-default-branch/5/feature%2Fx", "application/json", nil)
	require.NoError(t, err)
	resp.Body.Close()
	require.NotNil(t, got)
	assert.Equal(t, "/sub"+RelayPrefix+"/hook/set-default-branch/5/feature%2Fx", got.URL.EscapedPath())
	token, _ := strings.CutPrefix(got.Header.Get("Authorization"), "Bearer ")
	c, err := verifyToken(token, relayAudience, time.Now())
	require.NoError(t, err)
	assert.Equal(t, "p-1", c.Subject)
}

// An answer to a push that git cut short is ended with the message, in the side band or as an ERR line, also when git
// died in the middle of a packet; a complete one is left as it is.
func TestPushAnswerEnd(t *testing.T) {
	keepalive, report := "0005\x01", "0017\x01000eunpack ok\n00000000"
	for _, tc := range []struct {
		name, out string
		sideband  bool
		want      string // the packets read, "" = unchanged
	}{
		{"keepalives", keepalive + keepalive, true, "\x01|\x01|\x03msg\n|flush"},
		{"nothing", "", true, "\x03msg\n|flush"},
		{"nothing, no side band", "", false, "ERR msg\n|flush"},
		{"in a packet", "000a\x02ab", true, "\x02ab   |\x03msg\n|flush"},
		{"after a length", keepalive + "0007", true, "\x01|\x02  |\x03msg\n|flush"},
		{"after a length, no side band", "0006", false, "  |ERR msg\n|flush"},
		{"not pkt-lines", "zz", true, ""},
		{"in a length", keepalive + "00", true, "\x01|\x02|\x03msg\n|flush"},
		{"in a long length", "1", true, "\x02" + strings.Repeat(" ", 0x1000-5) + "|\x03msg\n|flush"},
		{"in a length, no side band", "00", false, " |ERR msg\n|flush"},
		{"complete", keepalive + report, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			a := &pushAnswer{w: &buf}
			for i := range len(tc.out) { // git's output comes in any pieces
				_, _ = a.Write([]byte{tc.out[i]})
			}
			a.end(tc.sideband, "msg")
			if tc.want == "" {
				assert.Equal(t, tc.out, buf.String())
				return
			}
			var got []string
			for s := buf.String(); s != ""; {
				require.GreaterOrEqual(t, len(s), 4)
				n, err := strconv.ParseUint(s[:4], 16, 16)
				require.NoError(t, err, s)
				if n == 0 {
					got, s = append(got, "flush"), s[4:]
					continue
				}
				require.LessOrEqual(t, int(n), len(s))
				got, s = append(got, s[4:n]), s[n:]
			}
			assert.Equal(t, tc.want, strings.Join(got, "|"))
		})
	}
}

// The client's capabilities are those of the first command.
func TestPushRequestSideband(t *testing.T) {
	zero := strings.Repeat("0", 40)
	line := func(caps string) string {
		l := zero + " " + zero + " refs/heads/main\x00" + caps + "\n"
		return fmt.Sprintf("%04x%s0000PACK", len(l)+4, l)
	}
	for req, want := range map[string]bool{
		line("report-status side-band-64k quiet"): true,
		line("report-status side-band"):           true,
		line("report-status"):                     false,
		line("report-status no-side-band-64k"):    false,
		"0000":                                    false,
		"":                                        false,
	} {
		p := &pushRequest{r: strings.NewReader(req)}
		_, _ = io.Copy(io.Discard, iotest.OneByteReader(p))
		assert.Equal(t, want, p.sideband(), req)
	}
}

// Run ends a push to blob storage whose answer the pod began and then cut short (git died, or the pod did) with the
// reason; without blob storage, it passes the same answer on unchanged.
func TestRunEndsCutPush(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	keepalive := "0005\x01"
	var trailer atomic.Value // the handler of a dropped answer can still run
	trailer.Store("")
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Trailer", errorTrailer)
		_, _ = io.WriteString(w, keepalive)
		w.(http.Flusher).Flush()
		if trailer.Load() == "" {
			panic(http.ErrAbortHandler) // the pod died
		}
		w.Header().Set(errorTrailer, trailer.Load().(string))
	}))
	defer pod.Close()
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()
	zero := strings.Repeat("0", 40)
	cmd := zero + " " + zero + " refs/heads/main\x00report-status side-band-64k\n"
	req := fmt.Sprintf("%04x%s0000", len(cmd)+4, cmd)
	run := func() (string, error) {
		var out strings.Builder
		err := Run(t.Context(), "p-1", "7.git", "receive-pack", false, nil, strings.NewReader(req), &out)
		return out.String(), err
	}
	ended := func(msg string) string { return fmt.Sprintf("%s%04x\x03%s\n0000", keepalive, len(msg)+6, msg) }

	out, err := run()
	require.Error(t, err)
	assert.Equal(t, keepalive, out, "not in blob storage: unchanged")

	defer test.MockVariableValue(&BlobContainer, func(context.Context, string, string) (string, error) {
		return "http://storage.invalid/c?sig=s", nil
	})()
	out, err = run()
	require.Error(t, err)
	assert.Equal(t, ended("the push was interrupted and may not be stored: fetch, then push again"), out)
	trailer.Store(gitblob.ErrRefMoved.Error())
	out, err = run()
	require.Error(t, err)
	assert.Equal(t, ended(gitblob.ErrRefMoved.Error()), out)
}
