// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package gitpod runs git over HTTP in Git pods (docs/git-pods.md): the main instances call Run for a repository on
// a routed share, and the Git pod of that share (gitdepo git-pod, Handler) runs git on its own volume.
// Every request carries a token that names the share, the repository folder, the git service and a hash of the
// forwarded environment, signed with the share's own key (ShareKey: derived from [git_pods] TOKEN_KEY, which only the
// main instances hold; a Git pod has only its share's key) and valid once for TokenLifetime. The hooks git runs in a Git pod reach the internal
// API of the main instances through the pod's relay (HookRelay), with a token for the share.
package gitpod

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"forgejo.org/modules/private"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"

	"github.com/golang-jwt/jwt/v5"
)

// TokenLifetime is how long a token is valid: it is checked once, when its request starts.
const TokenLifetime = time.Minute

// ShareKeyEnv carries a Git pod's share key from its Secret. It is no GITEA__ variable, so nothing writes it to an
// ini file; `gitdepo git-pod` reads it and removes it from its environment before anything runs git.
const ShareKeyEnv = "GITDEPO_GIT_POD_SHARE_KEY"

// UnavailableMessage is what a git request answers while the Git pod of its share can't be reached.
const UnavailableMessage = "This repository's Git server is starting, try again in a moment"

// UnavailableRetryAfter is the Retry-After, in seconds, of a refusal with UnavailableMessage.
const UnavailableRetryAfter = 10

// ErrUnavailable is a Git pod that can't be reached (not started yet, restarting).
var ErrUnavailable = errors.New(UnavailableMessage)

var shareKinds = []struct {
	kind    string
	pattern *regexp.Regexp
}{
	{setting.GitPodShareProject, regexp.MustCompile(`^p-[1-9][0-9]*(-o[1-9][0-9]*)?$`)},
	{setting.GitPodShareOrgDirect, regexp.MustCompile(`^o-[1-9][0-9]*-direct$`)},
	{setting.GitPodSharePersonal, regexp.MustCompile(`^u-[1-9][0-9]*$`)},
}

// ShareKind is the kind of a share that can have Git pods ([git_pods] SHARE_KINDS): a project share (p-<id> or
// p-<id>-o<org>), an organization's direct share (o-<id>-direct) or a personal share (u-<id>); "" for any other,
// also one longer than a share name may be (repostorage.ValidShare).
func ShareKind(share string) string {
	if !repostorage.ValidShare(share) {
		return ""
	}
	for _, k := range shareKinds {
		if k.pattern.MatchString(share) {
			return k.kind
		}
	}
	return ""
}

// Routed reports whether git for a repository on share runs in a Git pod: shares of a kind in [git_pods] SHARE_KINDS
// with [git_pods] ENABLED.
func Routed(share string) bool {
	return setting.GitPods.Enabled && setting.GitPods.ShareKinds[ShareKind(share)]
}

// ServiceName is the name of the Service, Deployment, PVC and key Secret of a share's Git pods: with INSTANCE in front,
// so they never collide with other objects of the namespace. INSTANCE is at most 16 characters, so the longest
// share (p-<19 digits>-o<19 digits>; o-<19 digits>-direct and u-<19 digits> are shorter) gives 63, the limit of a
// Service name.
func ServiceName(share string) string {
	return setting.GitPods.Instance + "-git-" + share
}

var namespaceOnce = sync.OnceValue(func() string {
	if setting.GitPods.Namespace != "" {
		return setting.GitPods.Namespace
	}
	b, _ := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	return strings.TrimSpace(string(b))
})

// Namespace is the namespace of the Git pods: [git_pods] NAMESPACE, else the instance's own.
func Namespace() string {
	return namespaceOnce()
}

// Address returns the base URL of a share's Git pods. A variable so tests can point it at an in-process pod.
var Address = func(share string) string {
	return fmt.Sprintf("http://%s.%s.svc:%d", ServiceName(share), Namespace(), setting.GitPods.Port)
}

type claims struct {
	jwt.RegisteredClaims
	Folder  string `json:"folder,omitempty"`
	Service string `json:"svc,omitempty"`
	Env     string `json:"env,omitempty"` // hash of the forwarded environment (envHeader)
}

const (
	gitAudience   = "gitdepo-git-pod"       // main instance -> Git pod: run git
	relayAudience = "gitdepo-git-pod-relay" // Git pod -> main instance: a hook's internal API call
)

// ShareKey is the key of one share's Git pods, derived from [git_pods] TOKEN_KEY: the controller gives each pod only
// its own, so a pod can sign tokens for its share only.
func ShareKey(share string) (string, error) {
	if setting.GitPods.TokenKey == "" {
		return "", errors.New("git pods need [git_pods] TOKEN_KEY")
	}
	mac := hmac.New(sha256.New, []byte(setting.GitPods.TokenKey))
	mac.Write([]byte("gitpod-share:" + share))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// signingKey is the key of share's tokens: from TOKEN_KEY in the main instances, from ShareKeyEnv in its
// Git pod.
func signingKey(share string) ([]byte, error) {
	key := setting.GitPods.ShareKey
	if setting.GitPods.TokenKey != "" {
		var err error
		if key, err = ShareKey(share); err != nil {
			return nil, err
		}
	}
	if key == "" {
		return nil, errors.New("git pods need [git_pods] TOKEN_KEY or a share key")
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte("gitdepo git pod token v2"))
	return mac.Sum(nil), nil
}

// clockSkew is how far ahead of the verifier's clock a token's issue time may be.
const clockSkew = 5 * time.Second

func newToken(c claims, now time.Time) (string, error) {
	key, err := signingKey(c.Subject)
	if err != nil {
		return "", err
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	c.ID = hex.EncodeToString(id)
	c.IssuedAt = jwt.NewNumericDate(now)
	c.ExpiresAt = jwt.NewNumericDate(now.Add(TokenLifetime))
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(key)
}

func verifyToken(token, aud string, now time.Time) (*claims, error) {
	var c claims
	if _, err := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithAudience(aud),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(clockSkew), jwt.WithTimeFunc(func() time.Time { return now }),
	).ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return signingKey(c.Subject) }); err != nil {
		return nil, err
	}
	if c.IssuedAt == nil || c.ExpiresAt.Sub(c.IssuedAt.Time) > TokenLifetime || c.ID == "" {
		return nil, errors.New("token lives too long or has no ID")
	}
	return &c, nil
}

// envHash is what a token says about the forwarded environment: the hash of its encoded form.
func envHash(encoded string) string {
	sum := sha256.Sum256([]byte(encoded))
	return hex.EncodeToString(sum[:])
}

// NewToken returns a token for one git service on one repository folder of share with the encoded forwarded
// environment env, valid from now for TokenLifetime.
func NewToken(share, folder, service, env string, now time.Time) (string, error) {
	return newToken(claims{
		RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{gitAudience}, Subject: share},
		Folder:           folder, Service: service, Env: envHash(env),
	}, now)
}

// VerifyToken checks that token was signed for exactly this share, folder, service and encoded environment and is
// valid at now, and returns its ID.
func VerifyToken(token, share, folder, service, env string, now time.Time) (id string, expires time.Time, err error) {
	c, err := verifyToken(token, gitAudience, now)
	if err != nil {
		return "", time.Time{}, err
	}
	if c.Subject != share || c.Folder != folder || c.Service != service || c.Env != envHash(env) {
		return "", time.Time{}, errors.New("token is for another share, repository, service or environment")
	}
	return c.ID, c.ExpiresAt.Time, nil
}

// usedTokens are the IDs of the tokens a Git pod took, until they expire: each is good for one request.
type usedTokens struct {
	mu  sync.Mutex
	ids map[string]time.Time
}

// use records id, kept until its token's expiry (plus the skew a check allows), and reports whether it was new.
func (u *usedTokens) use(id string, expires, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for k, exp := range u.ids {
		if now.After(exp) {
			delete(u.ids, k)
		}
	}
	if _, ok := u.ids[id]; ok {
		return false
	}
	u.ids[id] = expires.Add(clockSkew)
	return true
}

// NewRelayToken returns the token a share's Git pod sends with a hook's internal API call.
func NewRelayToken(share string, now time.Time) (string, error) {
	return newToken(claims{RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{relayAudience}, Subject: share}}, now)
}

// VerifyRelayToken checks a relay token and returns the share it was signed for, which must be routed to Git pods.
func VerifyRelayToken(token string, now time.Time) (string, error) {
	c, err := verifyToken(token, relayAudience, now)
	if err != nil {
		return "", err
	}
	if !Routed(c.Subject) {
		return "", errors.New("token is not for a share with Git pods")
	}
	return c.Subject, nil
}

// forwardedEnv are the variables a main instance passes to git in a Git pod: what the hooks read, nothing that
// changes git's or gitdepo's configuration.
var forwardedEnv = map[string]bool{
	"GIT_PROTOCOL": true, "SSH_ORIGINAL_COMMAND": true,
	private.EnvRepoName: true, private.EnvRepoUsername: true, private.EnvRepoID: true, private.EnvRepoIsWiki: true,
	private.EnvPusherName: true, private.EnvPusherEmail: true, private.EnvPusherID: true, private.EnvKeyID: true,
	private.EnvDeployPublicKeyID: true, private.EnvPRID: true, private.EnvMergeForwardPRID: true,
	private.EnvPushTrigger: true, private.EnvIsInternal: true, private.EnvAppURL: true, private.EnvActionTaskID: true,
	private.EnvAuditCredential: true, private.EnvAuditIP: true, private.EnvAuditRequestID: true, private.EnvAuditSudoBy: true,
}

// envHeader carries the forwarded variables, URL-encoded.
const envHeader = "Gitdepo-Env"

var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil // in the cluster, never through an outbound proxy
	return t
}()

// Run runs a git service ("upload-pack" or "receive-pack", --stateless-rpc, with --advertise-refs when advertise)
// on a repository folder of share in its Git pod: stdin is sent to git, git's output is copied to stdout. Only the
// variables of forwardedEnv in env reach git. A pod that can't be reached is ErrUnavailable.
func Run(ctx context.Context, share, folder, service string, advertise bool, env []string, stdin io.Reader, stdout io.Writer) error {
	vars := url.Values{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && forwardedEnv[k] {
			vars.Set(k, v)
		}
	}
	encoded := vars.Encode()
	token, err := NewToken(share, folder, service, encoded, time.Now())
	if err != nil {
		return err
	}
	q := url.Values{"folder": {folder}, "service": {service}}
	if advertise {
		q.Set("advertise", "1")
	}
	if stdin == nil {
		stdin = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, Address(share)+"/git?"+q.Encode(), stdin)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(envHeader, encoded)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if resp.StatusCode == http.StatusServiceUnavailable {
			return fmt.Errorf("%w: %s", ErrUnavailable, msg)
		}
		return fmt.Errorf("git pod %s answered %d: %s", share, resp.StatusCode, msg)
	}
	if _, err := io.Copy(stdout, resp.Body); err != nil {
		return err
	}
	// the pod sends the result of git after the output, as a trailer
	if e := resp.Trailer.Get(errorTrailer); e != "" {
		return fmt.Errorf("git %s in pod %s: %s", service, share, e)
	}
	return nil
}

// Healthy reports whether a ready Git pod of share answers: the Service sends a request only to ready pods, so this
// is false while the share is scaled to zero or its pods start.
func Healthy(ctx context.Context, share string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, Address(share)+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
