// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"

	auth_model "forgejo.org/models/auth"
	snippet_model "forgejo.org/models/snippet"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/services/context"
)

// snippetGit finds the snippet {id} of the context user and checks that the request may read it, or write it for
// a push. Pushes skip the repository hooks (internal push), as a snippet has no branch rules.
func snippetGit(ctx *context.Context, push bool) *snippet_model.Snippet {
	if !setting.Snippets.Enabled {
		ctx.PlainText(http.StatusNotFound, "Snippet not found")
		return nil
	}
	if s := setting.GetMaintenance(ctx); push && s.ReadOnly() {
		ctx.PlainText(http.StatusServiceUnavailable, s.Refusal())
		return nil
	}
	askAuth := func() {
		ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitdepo"`)
		ctx.Error(http.StatusUnauthorized)
	}
	if push && !ctx.IsSigned {
		askAuth()
		return nil
	}
	if ctx.IsSigned {
		if ctx.Authentication.IsPasswordAuthentication() {
			if _, err := auth_model.GetTwoFactorByUID(ctx, ctx.Doer.ID); err == nil {
				ctx.PlainText(http.StatusUnauthorized, "Users with two-factor authentication enabled cannot perform HTTP/HTTPS operations via plain username and password. Please create and use a personal access token on the user settings page")
				return nil
			} else if !auth_model.IsErrTwoFactorNotEnrolled(err) {
				ctx.ServerError("GetTwoFactorByUID", err)
				return nil
			}
		}
		if !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin {
			ctx.PlainText(http.StatusForbidden, "Your account is disabled.")
			return nil
		}
	}

	s, err := snippet_model.GetSnippet(ctx, ctx.ContextUser.ID, ctx.ParamsInt64(":id"))
	readable := false
	if err == nil {
		s.Owner = ctx.ContextUser
		if readable, err = snippet_model.CanRead(ctx, s, ctx.Doer); err != nil {
			ctx.ServerError("CanRead", err)
			return nil
		}
	} else if err != snippet_model.ErrSnippetNotExist {
		ctx.ServerError("GetSnippet", err)
		return nil
	}
	if !readable {
		if !ctx.IsSigned {
			askAuth()
		} else {
			ctx.PlainText(http.StatusNotFound, "Snippet not found")
		}
		return nil
	}
	if ctx.IsSigned && !snippetTokenAllows(ctx, s, push) {
		ctx.PlainText(http.StatusForbidden, "The access token may not access this snippet")
		return nil
	}
	if push {
		if ok, err := snippet_model.CanWrite(ctx, s.Owner, ctx.Doer); err != nil {
			ctx.ServerError("CanWrite", err)
			return nil
		} else if !ok {
			ctx.PlainText(http.StatusForbidden, "User permission denied")
			return nil
		}
	}
	return s
}

// snippetTokenAllows applies the scope of the request's token: the repository scope of the level, a public-only token
// only to a snippet that anonymous users see, and no token limited to some repositories.
func snippetTokenAllows(ctx *context.Context, s *snippet_model.Snippet, push bool) bool {
	if hasScope, scope := ctx.Authentication.Scope().Get(); hasScope {
		level := auth_model.Read
		if push {
			level = auth_model.Write
		}
		ok, err := scope.HasScope(auth_model.GetRequiredScopes(level, auth_model.AccessTokenScopeCategoryRepository)...)
		if err != nil || !ok {
			return false
		}
		if publicOnly, err := scope.PublicOnly(); err != nil {
			return false
		} else if publicOnly {
			if anon, err := snippet_model.CanRead(ctx, s, nil); err != nil || !anon {
				return false
			}
		}
	}
	if reducer := ctx.Authentication.Reducer(); reducer != nil && !reducer.AllowAdminOverride() {
		return false
	}
	return true
}

func snippetGitEnv() []string {
	return append(os.Environ(), private.EnvIsInternal+"=true")
}

// SnippetInfoRefs advertises the refs of a snippet (smart HTTP only).
func SnippetInfoRefs(ctx *context.Context) {
	service := getServiceType(ctx)
	cmd, err := prepareGitCmdWithAllowedService(ctx, service)
	if err != nil {
		ctx.PlainText(http.StatusNotFound, "Only the smart HTTP protocol is supported")
		return
	}
	s := snippetGit(ctx, service == "receive-pack")
	if s == nil {
		return
	}
	setHeaderNoCache(ctx)
	if git.OperationsFull() {
		refuseBusy(ctx)
		return
	}
	env := snippetGitEnv()
	if protocol := ctx.Req.Header.Get("Git-Protocol"); protocol != "" && safeGitProtocolHeader.MatchString(protocol) {
		env = append(env, "GIT_PROTOCOL="+protocol)
	}
	refs, _, err := cmd.AddArguments("--stateless-rpc", "--advertise-refs", ".").RunStdBytes(&git.RunOpts{Env: env, Dir: s.RepoPath()})
	if err != nil {
		log.Error("Advertise refs of snippet %d: %v", s.ID, err)
		ctx.Resp.WriteHeader(http.StatusInternalServerError)
		return
	}
	ctx.Resp.Header().Set("Content-Type", fmt.Sprintf("application/x-git-%s-advertisement", service))
	ctx.Resp.WriteHeader(http.StatusOK)
	_, _ = ctx.Resp.Write(packetWrite("# service=git-" + service + "\n"))
	_, _ = ctx.Resp.Write([]byte("0000"))
	_, _ = ctx.Resp.Write(refs)
}

// SnippetUploadPack serves a fetch or clone of a snippet.
func SnippetUploadPack(ctx *context.Context) {
	snippetRPC(ctx, "upload-pack")
}

// SnippetReceivePack serves a push to a snippet: its pack may be at most [snippets] MAX_SIZE.
func SnippetReceivePack(ctx *context.Context) {
	snippetRPC(ctx, "receive-pack")
}

func snippetRPC(ctx *context.Context, service string) {
	defer ctx.Req.Body.Close()
	push := service == "receive-pack"
	s := snippetGit(ctx, push)
	if s == nil {
		return
	}
	if ctx.Req.Header.Get("Content-Type") != fmt.Sprintf("application/x-git-%s-request", service) {
		ctx.Resp.WriteHeader(http.StatusUnauthorized)
		return
	}
	release := acquireGitOperation(ctx)
	if release == nil {
		return
	}
	defer release()

	var body io.Reader = ctx.Req.Body
	if ctx.Req.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(ctx.Req.Body)
		if err != nil {
			ctx.Resp.WriteHeader(http.StatusBadRequest)
			return
		}
		body = gz
	}
	env := snippetGitEnv()
	if protocol := ctx.Req.Header.Get("Git-Protocol"); protocol != "" && safeGitProtocolHeader.MatchString(protocol) {
		env = append(env, "GIT_PROTOCOL="+protocol)
	}
	cmd := git.NewCommand(ctx, "upload-pack")
	if push {
		cmd = git.NewCommand(ctx, "-c").AddDynamicArguments("receive.maxInputSize="+strconv.FormatInt(setting.Snippets.MaxSize, 10)).
			AddArguments("-c", "receive.denyDeletes=true", "receive-pack")
	} else if setting.Git.Timeout.Clone > 0 {
		cmd.AddOptionFormat("--timeout=%d", setting.Git.Timeout.Clone)
	}
	cmd.AddArguments("--stateless-rpc").AddDynamicArguments(s.RepoPath())
	ctx.Resp.Header().Set("Content-Type", fmt.Sprintf("application/x-git-%s-result", service))
	var stderr bytes.Buffer
	if err := cmd.Run(&git.RunOpts{Dir: s.RepoPath(), Env: env, Stdin: body, Stdout: ctx.Resp, Stderr: &stderr, UseContextTimeout: true}); err != nil {
		if !git.IsErrCanceledOrKilled(err) {
			log.Error("Serve %s of snippet %d: %v - %s", service, s.ID, err, stderr.String())
		}
		return
	}
	if push {
		if err := snippet_model.Touch(ctx, s.ID); err != nil {
			log.Error("Touch snippet %d: %v", s.ID, err)
		}
	}
}
