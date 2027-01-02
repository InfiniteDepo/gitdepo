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
	"strconv"
	"strings"
	"sync"
	"time"

	"forgejo.org/modules/gitblob"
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

// BlobContainer returns the URL, with a SAS for that container only, of a repository in blob storage, for Git pods
// started with --blob (modules/gitblob). Nil: the Git pods mount the share. The main instances don't set it yet: their
// own git work and their hook checks still read the share (docs/git-blob-storage.md).
var BlobContainer func(ctx context.Context, share, folder string) (string, error)

// blobContainerVar carries it along with the forwarded variables, so the token covers it; it never reaches git.
const blobContainerVar = "GITDEPO_BLOB_CONTAINER"

// envHeader carries the forwarded variables, URL-encoded.
const envHeader = private.GitPodEnvHeader

var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil // in the cluster, never through an outbound proxy
	return t
}()

// Run runs a git service ("upload-pack" or "receive-pack", --stateless-rpc, with --advertise-refs when advertise)
// on a repository folder of share in its Git pod: stdin is sent to git, git's output is copied to stdout. Only the
// variables of forwardedEnv in env reach git. A pod that can't be reached is ErrUnavailable.
func Run(ctx context.Context, share, folder, service string, advertise bool, env []string, stdin io.Reader, stdout io.Writer) error {
	q := url.Values{"folder": {folder}, "service": {service}}
	if advertise {
		q.Set("advertise", "1")
	}
	// a push to blob storage can fail after git's keepalives began the answer: then it is ended here (pushAnswer.end)
	var head *pushRequest
	var answer *pushAnswer
	if BlobContainer != nil && service == "receive-pack" && !advertise && stdin != nil {
		head, answer = &pushRequest{r: stdin}, &pushAnswer{w: stdout}
		stdin, stdout = head, answer
	}
	resp, err := post(ctx, share, "/git", service, q, env, stdin)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(stdout, resp.Body)
	// the pod sends the result of git after the output, as a trailer
	e := resp.Trailer.Get(errorTrailer)
	if err == nil && e != "" {
		err = fmt.Errorf("git %s in pod %s: %s", service, share, e)
	}
	if err != nil && answer != nil {
		msg := "the push was interrupted and may not be stored: fetch, then push again"
		if e == gitblob.ErrRefMoved.Error() {
			msg = e
		}
		answer.end(head.sideband(), msg)
	}
	return err
}

// maxPktLine is the longest pkt-line of git's protocol, with its length.
const maxPktLine = 65520

// pushRequest passes a push's request on and keeps its first pkt-line: the first command, with the client's
// capabilities.
type pushRequest struct {
	r  io.Reader
	mu sync.Mutex // the transport reads the request while Run reads the answer
	b  []byte
}

func (p *pushRequest) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.mu.Lock()
	if k := min(n, maxPktLine-len(p.b)); k > 0 {
		p.b = append(p.b, b[:k]...)
	}
	p.mu.Unlock()
	return n, err
}

// sideband reports whether the client asked for git's side band: then receive-pack's whole answer is in it.
func (p *pushRequest) sideband() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.b) < 4 {
		return false
	}
	n, err := strconv.ParseUint(string(p.b[:4]), 16, 16)
	if err != nil || n < 4 || int(n) > len(p.b) {
		return false
	}
	_, caps, _ := strings.Cut(string(p.b[4:n]), "\x00")
	for c := range strings.FieldsSeq(caps) {
		if c == "side-band-64k" || c == "side-band" {
			return true
		}
	}
	return false
}

// pushAnswer passes git's answer to a push on and follows its pkt-lines. receive-pack ends a complete answer with a
// flush; one that ends otherwise leaves the client waiting for the rest, until end ends it.
type pushAnswer struct {
	w      io.Writer
	hdr    []byte // what came of the length of the packet being written
	left   int    // bytes of the packet still to come after its length
	band   bool   // the next of them is the packet's first: the band, in the side band
	flush  bool   // the last packet was a flush
	broken bool   // not pkt-lines
}

func (a *pushAnswer) Write(p []byte) (int, error) {
	n, err := a.w.Write(p)
	for b := p[:n]; len(b) > 0 && !a.broken; {
		if a.left > 0 {
			k := min(a.left, len(b))
			a.left, a.band, b = a.left-k, false, b[k:]
			continue
		}
		k := min(4-len(a.hdr), len(b))
		a.hdr, b = append(a.hdr, b[:k]...), b[k:]
		if len(a.hdr) < 4 {
			break
		}
		l, err := strconv.ParseUint(string(a.hdr), 16, 16)
		a.hdr = a.hdr[:0]
		switch {
		case err != nil || l == 3 || l > maxPktLine:
			a.broken = true
		case l < 4: // flush, delimiter, end of response
			a.flush = l == 0
		default:
			a.flush, a.left, a.band = false, int(l)-4, true
		}
	}
	return n, err
}

// end ends an answer that git cut short with msg for the client, as an error in the side band or an ERR line,
// and a flush. A packet that git died in the middle of is filled up first, with a length that is no flush.
func (a *pushAnswer) end(sideband bool, msg string) {
	if a.broken || a.flush && a.left == 0 && len(a.hdr) == 0 {
		return // complete: the client has git's report
	}
	var b []byte
	if len(a.hdr) > 0 {
		h := string(a.hdr) + strings.Repeat("0", 4-len(a.hdr))
		if strings.Trim(string(a.hdr), "0") == "" {
			h = string(a.hdr) + strings.Repeat("0", 3-len(a.hdr)) + "5"
		}
		l, err := strconv.ParseUint(h, 16, 16)
		if err != nil {
			return // not pkt-lines
		}
		b, a.left, a.band = append(b, h[len(a.hdr):]...), int(l)-4, true
	}
	if sideband && a.band && a.left > 0 {
		b, a.left = append(b, 2), a.left-1 // progress
	}
	b = append(b, strings.Repeat(" ", a.left)...)
	line := "ERR " + msg + "\n"
	if sideband {
		line = "\x03" + msg + "\n"
	}
	b = fmt.Appendf(b, "%04x%s0000", len(line)+4, line)
	_, _ = a.w.Write(b)
}

// SSHServices are the git services StartSSH runs: what an SSH client may ask for (cmd/serv's git verbs).
var SSHServices = []string{"upload-pack", "receive-pack", "upload-archive"}

// sshTokenService is the service a token of StartSSH names: never one of Run's, so neither takes the other's token.
func sshTokenService(service string) string {
	return "ssh-" + service
}

// SSHSession is git running as over SSH in a Git pod (StartSSH).
type SSHSession struct {
	share, service string
	resp           *http.Response
	cancel         context.CancelFunc
}

// sshAnswerTimeout is how long StartSSH waits for the pod's answer, which its handler sends before git starts: an
// HTTP/1 server that refuses before reading the body (something other than the pod's handler) first waits for the
// body, which StartSSH sends only after the answer.
var sshAnswerTimeout = 30 * time.Second

// StartSSH starts a git service of SSHServices on a repository folder of share in its Git pod as over SSH (not
// stateless: both directions stream at once). stdin is sent to git as it comes; only the variables of
// forwardedEnv in env reach git. A pod that can't be reached is ErrUnavailable; ctx ending stops git in the pod.
func StartSSH(ctx context.Context, share, folder, service string, env []string, stdin io.Reader) (*SSHSession, error) {
	// stdin goes once the pod took the request: a refusal must not take any of it
	gate := private.NewGatedReader(stdin)
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(sshAnswerTimeout, cancel)
	context.AfterFunc(ctx, func() { gate.Decide(false) }) // a cancelled request waits for its body to end
	resp, err := post(ctx, share, "/ssh", sshTokenService(service), url.Values{"folder": {folder}, "service": {service}}, env, gate)
	if !timer.Stop() { // the timeout cancelled the request, also one whose answer came at that moment
		if err == nil {
			resp.Body.Close()
		}
		err = fmt.Errorf("%w: no answer within %s", ErrUnavailable, sshAnswerTimeout)
	}
	gate.Decide(err == nil)
	if err != nil {
		cancel()
		return nil, err
	}
	return &SSHSession{share: share, service: service, resp: resp, cancel: cancel}, nil
}

// Wait copies git's output to stdout as it comes and returns git's exit code and the end of its stderr (at most
// maxSSHStderr bytes) once git ended.
func (s *SSHSession) Wait(stdout io.Writer) (exit int, stderr string, err error) {
	defer s.cancel()
	defer s.resp.Body.Close()
	if _, err := io.Copy(stdout, s.resp.Body); err != nil {
		return 0, "", err
	}
	code, err := strconv.Atoi(s.resp.Trailer.Get(ExitTrailer))
	if err != nil {
		return 0, "", fmt.Errorf("git %s in pod %s ended without an exit code", s.service, s.share)
	}
	stderr, _ = url.QueryUnescape(s.resp.Trailer.Get(StderrTrailer))
	return code, stderr, nil
}

// EncodeEnv encodes the variables of env that a Git pod takes (forwardedEnv), for a request.
func EncodeEnv(env []string) string {
	vars := url.Values{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && forwardedEnv[k] {
			vars.Set(k, v)
		}
	}
	return vars.Encode()
}

// DecodeEnv is the environment EncodeEnv encoded: only the variables a Git pod takes.
func DecodeEnv(encoded string) []string {
	vars, _ := url.ParseQuery(encoded)
	env := make([]string, 0, len(vars))
	for k, v := range vars {
		if forwardedEnv[k] && len(v) == 1 {
			env = append(env, k+"="+v[0])
		}
	}
	return env
}

// headTokenService is the service a token of SetHead names: no git service, so neither takes the other's token.
const headTokenService = "set-head"

// headVar carries SetHead's branch along with the forwarded variables, so the token covers it.
const headVar = "GITDEPO_HEAD"

// setHeadTries is how often SetHead asks a pod: a pod that can't be reached may have stored the change already, and
// setting the same head again changes nothing.
var setHeadTries, setHeadRetryDelay = 3, time.Second

// SetHead makes branch (which need not exist) the default branch of a repository folder of share in blob storage
// (BlobContainer), through a Git pod of the share started with --blob. It is stored once this returns nil.
func SetHead(ctx context.Context, share, folder, branch string) error {
	if !gitblob.ValidBranch(branch) {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	var err error
	for try := range setHeadTries {
		if try > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(ctx.Err(), err)
			case <-time.After(setHeadRetryDelay):
			}
		}
		var resp *http.Response
		if resp, err = send(ctx, share, "/head", headTokenService, url.Values{"folder": {folder}}, url.Values{headVar: {branch}}.Encode(), nil); err == nil {
			resp.Body.Close()
			return nil
		}
		if !errors.Is(err, ErrUnavailable) {
			return err
		}
	}
	return err
}

// post sends a git request to share's Git pod at path, with a token for tokenService on q's folder and the
// forwarded variables of env, and returns its answer once it is 200.
func post(ctx context.Context, share, path, tokenService string, q url.Values, env []string, stdin io.Reader) (*http.Response, error) {
	return send(ctx, share, path, tokenService, q, EncodeEnv(env), stdin)
}

// send is post with the variables already encoded.
func send(ctx context.Context, share, path, tokenService string, q url.Values, encoded string, stdin io.Reader) (*http.Response, error) {
	if BlobContainer != nil {
		containerURL, err := BlobContainer(ctx, share, q.Get("folder"))
		if err != nil {
			return nil, err
		}
		encoded += "&" + url.Values{blobContainerVar: {containerURL}}.Encode()
	}
	token, err := NewToken(share, q.Get("folder"), tokenService, encoded, time.Now())
	if err != nil {
		return nil, err
	}
	if stdin == nil {
		stdin = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, Address(share)+path+"?"+q.Encode(), stdin)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(envHeader, encoded)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if resp.StatusCode == http.StatusServiceUnavailable {
			return nil, fmt.Errorf("%w: %s", ErrUnavailable, msg)
		}
		return nil, fmt.Errorf("git pod %s answered %d: %s", share, resp.StatusCode, msg)
	}
	return resp, nil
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
