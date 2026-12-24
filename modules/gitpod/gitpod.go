// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package gitpod runs git over HTTP in project Git pods (docs/git-pods.md): the main instances call Run for a
// repository on a project share, and the Git pod of that share (gitdepo git-pod, Handler) runs git on its own volume.
// Every request carries a token that names the share, the repository folder and the git service, signed with a key
// derived from [git_pods] TOKEN_KEY and valid for TokenLifetime. The hooks git runs in a Git pod reach the internal
// API of the main instances through the pod's relay (HookRelay), with a token for the share.
package gitpod

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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

// UnavailableMessage is what a git request answers while the Git pod of its project can't be reached.
const UnavailableMessage = "This project's Git server is starting, try again in a moment"

// UnavailableRetryAfter is the Retry-After, in seconds, of a refusal with UnavailableMessage.
const UnavailableRetryAfter = 10

// ErrUnavailable is a Git pod that can't be reached (not started yet, restarting).
var ErrUnavailable = errors.New(UnavailableMessage)

// Routed reports whether git for a repository on share runs in a Git pod: project shares (p-...) with [git_pods]
// ENABLED.
func Routed(share string) bool {
	return setting.GitPods.Enabled && strings.HasPrefix(share, "p-")
}

// ServiceName is the name of the Service and Deployment of a share's Git pods.
func ServiceName(share string) string {
	return "git-" + share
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
}

const (
	gitAudience   = "gitdepo-git-pod"       // main instance -> Git pod: run git
	relayAudience = "gitdepo-git-pod-relay" // Git pod -> main instance: a hook's internal API call
)

func signingKey() ([]byte, error) {
	if setting.GitPods.TokenKey == "" {
		return nil, errors.New("git pods need [git_pods] TOKEN_KEY")
	}
	mac := hmac.New(sha256.New, []byte(setting.GitPods.TokenKey))
	mac.Write([]byte("gitdepo git pod token v1"))
	return mac.Sum(nil), nil
}

func newToken(c claims, now time.Time) (string, error) {
	key, err := signingKey()
	if err != nil {
		return "", err
	}
	c.IssuedAt = jwt.NewNumericDate(now)
	c.ExpiresAt = jwt.NewNumericDate(now.Add(TokenLifetime))
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(key)
}

func verifyToken(token, aud string, now time.Time) (*claims, error) {
	key, err := signingKey()
	if err != nil {
		return nil, err
	}
	var c claims
	if _, err := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithAudience(aud),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithTimeFunc(func() time.Time { return now }),
	).ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return key, nil }); err != nil {
		return nil, err
	}
	if c.IssuedAt == nil || c.ExpiresAt.Sub(c.IssuedAt.Time) > TokenLifetime {
		return nil, errors.New("token lives too long")
	}
	return &c, nil
}

// NewToken returns a token for one git service on one repository folder of share, valid from now for TokenLifetime.
func NewToken(share, folder, service string, now time.Time) (string, error) {
	return newToken(claims{
		RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{gitAudience}, Subject: share},
		Folder:           folder, Service: service,
	}, now)
}

// VerifyToken checks that token was signed for exactly this share, folder and service and is valid at now.
func VerifyToken(token, share, folder, service string, now time.Time) error {
	c, err := verifyToken(token, gitAudience, now)
	if err != nil {
		return err
	}
	if c.Subject != share || c.Folder != folder || c.Service != service {
		return errors.New("token is for another share, repository or service")
	}
	return nil
}

// NewRelayToken returns the token a share's Git pod sends with a hook's internal API call.
func NewRelayToken(share string, now time.Time) (string, error) {
	return newToken(claims{RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{relayAudience}, Subject: share}}, now)
}

// VerifyRelayToken checks a relay token and returns the project share it was signed for.
func VerifyRelayToken(token string, now time.Time) (string, error) {
	c, err := verifyToken(token, relayAudience, now)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(c.Subject, "p-") || !repostorage.ValidShare(c.Subject) {
		return "", errors.New("token is not for a project share")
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
	token, err := NewToken(share, folder, service, time.Now())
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
	vars := url.Values{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && forwardedEnv[k] {
			vars.Set(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(envHeader, vars.Encode())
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
