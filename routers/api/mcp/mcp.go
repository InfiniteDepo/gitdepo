// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package mcp serves the Model Context Protocol at /api/mcp: stateless streamable HTTP, token credentials only.
//
// Every tool answers by sending requests, with the caller's own Authorization header, client address and context, to
// the native API router (/api/v1): read tools only GETs, write tools a request to the fixed routes they name. So a tool
// reads and changes exactly what the caller could over the API: authentication, token scopes and repository limits,
// permissions, units, trash, 2FA, IP allowlist, rate limits, branch protection, approvals and merge vetoes are the
// API's own checks, never a copy of them. Only the Authorization header is passed on, never a cookie.
package mcp

import (
	"bytes"
	stdctx "context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/web/middleware"
	"forgejo.org/routers/api/shared"
	"forgejo.org/routers/common"
	auth_service "forgejo.org/services/auth"
	"forgejo.org/services/context"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxRequestBody caps an MCP request body: a commit of maxCommitBytes sent as base64 fits.
	maxRequestBody = 16 << 20
	// maxResponse caps a JSON answer of the API; a larger one is refused (narrow the request).
	maxResponse = 8 << 20
	// maxText caps a file read and a diff.
	maxText = 1 << 20
	// maxLimit is the most items of one page.
	maxLimit = 100
)

// tokenCredentials are the credentials MCP accepts: bearer tokens. A password or a reverse proxy's header is a
// credential a person types or a browser sends by itself, never one an assistant should hold.
var tokenCredentials = map[string]bool{
	audit_model.CredentialAccessToken:           true,
	audit_model.CredentialOAuth2Grant:           true,
	audit_model.CredentialAuthorizedIntegration: true,
	audit_model.CredentialActionsTask:           true,
}

var schemas = mcp.NewSchemaCache()

// sudoHeaders are the headers with which the API acts as another user.
var sudoHeaders = []string{"Sudo", "X-Gitea-Sudo", "X-Forgejo-Sudo"}

// Handlers serve MCP at one route; api is the native API router mounted at /api/v1, which answers the tools.
func Handlers(api http.Handler) []any {
	h := mcp.NewStreamableHTTPHandler(func(req *http.Request) *mcp.Server {
		return newServer(&caller{api: api, ctx: context.GetAPIContext(req)})
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// a token is never sent by a browser on its own, so DNS rebinding gains nothing; a reverse proxy on the same
		// host forwards a public Host header to a loopback address, which this check would refuse
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxRequestBody,
	})
	return append(append([]any{markMCP}, shared.Middlewares()...), common.IPAllowlistAPI, common.CredentialUsedAPI, common.MaintenanceAPI, func(ctx *context.APIContext) {
		// sudo is never passed on to the tools: refuse it rather than answer with the admin's own view
		if ctx.Req.URL.Query().Has("sudo") || slices.ContainsFunc(sudoHeaders, func(h string) bool { return ctx.Req.Header.Get(h) != "" }) {
			ctx.Error(http.StatusBadRequest, "MCP", "sudo is not supported")
			return
		}
		if a := audit_model.ActorFromContext(ctx); ctx.Doer() == nil || a == nil || !tokenCredentials[a.Credential.Type] {
			ctx.Error(http.StatusUnauthorized, "MCP", "an access token or OAuth2 token is required")
			return
		}
		h.ServeHTTP(ctx.Resp, ctx.Req)
	})
}

// markMCP marks the request as an MCP request (auth_service.WithMCPRequest), before authentication, and adds the
// MCP challenge to every 401, whichever check refused: it names the protected resource metadata (RFC 9728), where an
// OAuth client finds the authorization server.
func markMCP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		next.ServeHTTP(challenge{w}, req.WithContext(auth_service.WithMCPRequest(req.Context())))
	})
}

// challenge sets the MCP WWW-Authenticate header on a 401.
type challenge struct{ http.ResponseWriter }

func (w challenge) WriteHeader(status int) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q, resource_metadata=%q, scope=%q`,
			setting.AppName, setting.AppURL+".well-known/oauth-protected-resource/api/mcp", strings.Join(auth_service.MCPDefaultScopes, " ")))
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w challenge) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// caller is one MCP request: the API context of the caller and the API router.
type caller struct {
	api        http.Handler
	ctx        *context.APIContext
	registered map[string]bool // the tools of the caller's server
}

// allows reports whether the token's scopes include every one of scopes; a credential without scopes allows all, as
// in the API.
func (c *caller) allows(scopes []auth_model.AccessTokenScope) bool {
	has, scope := c.ctx.Authentication().Scope().Get()
	if !has || len(scopes) == 0 {
		return true
	}
	ok, err := scope.HasScope(scopes...)
	return err == nil && ok
}

// apiError is a refused or failed API request: its status and the API's message.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("%d %s", e.status, http.StatusText(e.status))
	}
	return fmt.Sprintf("%d %s: %s", e.status, http.StatusText(e.status), e.message)
}

// errTooLarge stops the API handler writing an answer beyond the capture's limit.
var errTooLarge = errors.New("the answer is larger than the limit")

// capture keeps the first limit bytes of an API answer; a write beyond them is refused, so the handler stops early.
type capture struct {
	header http.Header
	status int
	body   bytes.Buffer
	limit  int
	over   bool
}

func (w *capture) Header() http.Header { return w.header }

func (w *capture) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *capture) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if room := w.limit - w.body.Len(); len(p) > room {
		n, _ := w.body.Write(p[:max(room, 0)])
		w.over = true
		return n, errTooLarge
	}
	return w.body.Write(p)
}

// get sends a GET of path (escaped, below /api/v1) with query to the API as the caller, and returns its answer, at
// most limit bytes of it. It follows one redirect within the API (a renamed or moved repository); any other answer
// but 2xx is an error.
func (c *caller) get(path string, query url.Values, limit int) (*capture, error) {
	u, err := url.Parse("/api/v1" + path)
	if err != nil {
		return nil, err
	}
	u.RawQuery = query.Encode()
	w, err := c.dispatch(http.MethodGet, u, nil, limit)
	if err != nil {
		return nil, err
	}
	if w.status >= http.StatusMultipleChoices && w.status < http.StatusBadRequest {
		if next := apiRedirect(w.header.Get("Location")); next != nil {
			if w, err = c.dispatch(http.MethodGet, next, nil, limit); err != nil {
				return nil, err
			}
		}
	}
	if err := answerError(w); err != nil {
		return nil, err
	}
	return w, nil
}

// answerError is the error of an API answer other than 2xx.
func answerError(w *capture) error {
	if w.status >= http.StatusOK && w.status < http.StatusMultipleChoices {
		return nil
	}
	var body struct {
		Message string `json:"message"`
	}
	if w.status >= http.StatusBadRequest {
		_ = json.Unmarshal(w.body.Bytes(), &body)
	}
	if w.status < http.StatusBadRequest && w.header.Get("Location") != "" {
		body.Message = "the repository was renamed or moved: git_repo_get names it"
	}
	return &apiError{status: w.status, message: body.Message}
}

// errReadOnly refuses a write tool in read-only maintenance mode.
func errReadOnly(s setting.MaintenanceState) error {
	msg := "the instance is in read-only maintenance mode: writes are refused"
	if s.Message != "" {
		msg += " (" + s.Message + ")"
	}
	return &apiError{status: http.StatusServiceUnavailable, message: msg}
}

// truncatedAnswer answers a write that succeeded with an answer longer than the capture's limit.
var truncatedAnswer = rawJSON(`{"ok":true,"truncated":true}`)

// send sends a write (POST, PATCH or DELETE) of body as JSON to path (escaped, below /api/v1) as the caller, and
// returns the API's answer, at most limit bytes. It never follows a redirect: a write goes to the repository the
// caller named.
func (c *caller) send(method, path string, body any, limit int) (rawJSON, error) {
	if s := setting.GetMaintenance(c.ctx); s.ReadOnly() {
		return nil, errReadOnly(s) // the API would refuse it too; say why
	}
	return c.exchange(method, path, body, limit)
}

// postRead sends a POST that only reads (one of common.MaintenanceReadRoutes), so it works in read-only mode too.
func (c *caller) postRead(path string, body any) (rawJSON, error) {
	return c.exchange(http.MethodPost, path, body, maxResponse)
}

func (c *caller) exchange(method, path string, body any, limit int) (rawJSON, error) {
	u, err := url.Parse("/api/v1" + path)
	if err != nil {
		return nil, err
	}
	var b []byte
	if body != nil {
		if b, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	w, err := c.dispatch(method, u, b, limit)
	if err != nil {
		return nil, err
	}
	if err := answerError(w); err != nil {
		return nil, err
	}
	if w.over {
		// the write succeeded; an error would make the agent send it again
		return truncatedAnswer, nil
	}
	if w.body.Len() == 0 {
		return rawJSON(`{"ok":true}`), nil
	}
	if !json.Valid(w.body.Bytes()) {
		return nil, errors.New("unexpected answer")
	}
	return rawJSON(w.body.Bytes()), nil
}

// apiRedirect is the API URL a redirect points to, or nil when it points anywhere else.
func apiRedirect(location string) *url.URL {
	u, err := url.Parse(location)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return nil
	}
	p, ok := strings.CutPrefix(u.EscapedPath(), setting.AppSubURL)
	if !ok || !strings.HasPrefix(p, "/api/v1/") {
		return nil
	}
	next, err := url.Parse(p)
	if err != nil {
		return nil
	}
	next.RawQuery = u.RawQuery
	return next
}

// dispatch serves the API request u (path below /api/v1, escaped) with a JSON body as the caller.
func (c *caller) dispatch(method string, u *url.URL, body []byte, limit int) (*capture, error) {
	outer := c.ctx.Req
	rctx := chi.NewRouteContext()
	rctx.RoutePath = strings.TrimPrefix(u.EscapedPath(), "/api/v1") // as the mount at /api/v1 leaves it
	rctx.RoutePatterns = []string{"/api/v1/*"}
	ctx := stdctx.WithValue(middleware.WithFormState(middleware.WithContextData(outer.Context())), chi.RouteCtxKey, rctx)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.URL, req.RequestURI = u, u.RequestURI()
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Host, req.RemoteAddr = outer.Host, outer.RemoteAddr
	for _, h := range []string{"Authorization", "User-Agent"} {
		if v := outer.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	w := &capture{header: http.Header{}, limit: limit}
	c.api.ServeHTTP(w, req)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w, nil
}

// rawJSON is an API answer passed on as it is.
type rawJSON []byte

func (r rawJSON) MarshalJSON() ([]byte, error) { return r, nil }

func (r *rawJSON) UnmarshalJSON(b []byte) error {
	*r = append((*r)[:0], b...)
	return nil
}

// getJSON is get for a JSON answer.
func (c *caller) getJSON(path string, query url.Values) (rawJSON, http.Header, error) {
	w, err := c.get(path, query, maxResponse)
	if err != nil {
		return nil, nil, err
	}
	if w.over {
		return nil, nil, errors.New("the answer is too large: ask for fewer items")
	}
	if !json.Valid(w.body.Bytes()) {
		return nil, nil, errors.New("unexpected answer")
	}
	return rawJSON(w.body.Bytes()), w.header, nil
}

// object answers one API object.
func (c *caller) object(path string, query url.Values) (rawJSON, error) {
	body, _, err := c.getJSON(path, query)
	return body, err
}

// page is a list tool's paging input.
type page struct {
	Page  int `json:"page,omitempty" jsonschema:"page number, from 1"`
	Limit int `json:"limit,omitempty" jsonschema:"items per page, at most 100 (default 30)"`
}

func (p page) query(q url.Values) url.Values {
	if q == nil {
		q = url.Values{}
	}
	q.Set("page", strconv.Itoa(max(p.Page, 1)))
	q.Set("limit", strconv.Itoa(p.limit()))
	return q
}

func (p page) limit() int {
	if p.Limit <= 0 {
		return 30
	}
	return min(p.Limit, maxLimit)
}

// list answers one page of an API list as {"items": [...], "next_page": n}; next_page is 0 on the last page.
func (c *caller) list(path string, q url.Values, p page) (any, error) {
	body, header, err := c.getJSON(path, p.query(q))
	if err != nil {
		return nil, err
	}
	var items []rawJSON
	if err := json.Unmarshal(body, &items); err != nil {
		var wrapped struct { // /repos/search answers {"ok": ..., "data": [...]}
			Data []rawJSON `json:"data"`
		}
		if err := json.Unmarshal(body, &wrapped); err != nil {
			return nil, errors.New("unexpected answer")
		}
		items = wrapped.Data
	}
	if items == nil {
		items = []rawJSON{}
	}
	pageNo, next := max(p.Page, 1), 0
	if total, err := strconv.Atoi(header.Get("X-Total-Count")); err == nil {
		if pageNo*p.limit() < total {
			next = pageNo + 1
		}
	} else if len(items) >= p.limit() {
		next = pageNo + 1
	}
	out := map[string]any{"items": items, "next_page": next}
	if header.Get("X-Search-Incomplete") == "true" { // a code search at a ref stopped at a limit
		out["incomplete"] = true
	}
	if ignored := header.Get("X-Search-Ignored"); ignored != "" { // parts of the query the code indexer left out
		out["ignored"] = strings.Fields(ignored)
	}
	return out, nil
}

// repoRef is a repository by its full name: owner/repo, or owner/project/repo for one in a project.
type repoRef struct {
	Repo string `json:"repo" jsonschema:"the repository: owner/repo, or owner/project/repo for a repository in a project"`
}

// parts splits the full name into owner, project ("" at the root) and name.
func (r repoRef) parts() (owner, project, name string, err error) {
	segs := strings.Split(r.Repo, "/")
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return "", "", "", errors.New("repo must be owner/repo or owner/project/repo")
		}
	}
	switch len(segs) {
	case 2:
		return segs[0], "", segs[1], nil
	case 3:
		return segs[0], segs[1], segs[2], nil
	}
	return "", "", "", errors.New("repo must be owner/repo or owner/project/repo")
}

// path is the API path of the repository, as mountRepoRoutes serves it, followed by the escaped rest.
func (r repoRef) path(rest ...string) (string, error) {
	owner, project, name, err := r.parts()
	if err != nil {
		return "", err
	}
	p := "/repos/" + url.PathEscape(owner) + "/"
	if project != "" {
		p += url.PathEscape(project) + "/" + url.PathEscape(name) + "/-"
	} else {
		p += url.PathEscape(name)
	}
	return p + strings.Join(rest, ""), nil
}

// escapePath escapes every segment of a slash-separated path (a file path or a ref).
func escapePath(p string) string {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// record writes the tool call to the audit log with the request's credential: a successful one with the repository
// or organization it read, a failed one (aggregated per client, credential, tool and status) with the actor as target.
func (c *caller) record(tool, repo, org string, err error) {
	a := audit_model.ActorFromContext(c.ctx)
	if a == nil {
		return
	}
	status := http.StatusOK
	if err != nil {
		status = http.StatusUnprocessableEntity
		if e, ok := errors.AsType[*apiError](err); ok {
			status = e.status
		}
	}
	ev := audit_model.Event{Action: "activity.mcp.tool", Result: audit_model.ResultSuccess, SubjectUserID: a.ID, TargetType: "mcp_tool"}
	target := ""
	if err == nil {
		// the call succeeded, so the caller can read what it names
		if r, _ := (repoRef{repo}).resolve(c.ctx); repo != "" && r != nil {
			ev.OwnerID, ev.GroupID, ev.RepoID, ev.TargetID, ev.TargetName, target = r.OwnerID, r.GroupID, r.ID, r.ID, r.FullName(), "repo"
		} else if org != "" {
			if o, _ := user_model.GetUserByName(c.ctx, org); o != nil {
				ev.OwnerID, ev.TargetID, ev.TargetName, target = o.ID, o.ID, o.Name, "org"
			}
		}
	}
	if target == "" {
		ev.OwnerID, ev.TargetID, ev.TargetName, target = a.ID, a.ID, a.Name, "user"
	}
	ev.Data = map[string]any{"tool": tool, "status": status, "target": target}
	if err == nil {
		audit_model.RecordActivity(c.ctx, ev)
		return
	}
	ev.Result = audit_model.ResultFailure
	key := strings.Join([]string{audit_model.IPKey(a, 48), a.Credential.Type, strconv.FormatInt(a.Credential.ID, 10), tool, strconv.Itoa(status)}, "|")
	audit_model.RecordAggregated(c.ctx, ev, key)
}

// resolve finds the repository the reference names, for the audit log only (after the API allowed the call).
func (r repoRef) resolve(ctx stdctx.Context) (*repo_model.Repository, error) {
	owner, project, name, err := r.parts()
	if err != nil {
		return nil, err
	}
	return repo_model.GetRepositoryByRef(ctx, owner, project, name)
}
