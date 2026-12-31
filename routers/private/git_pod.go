// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/web"
)

// gitPodHookPath is what a Git pod's hooks may call: the hook routes of one repository (the ID in group 1 or 2).
var gitPodHookPath = regexp.MustCompile(`^/hook/(?:(?:pre-receive|post-receive|push-audit|proc-receive)/([0-9]+)|set-default-branch/([0-9]+)/[^/]+)$`)

// maxGitPodHookBody is the largest call a Git pod's hook makes: the facts about a push (base64 in JSON) and its options.
const maxGitPodHookBody = 2 * private.MaxPushFactData

// GitPodRelayRoutes serves the internal API calls a project Git pod relays for its hooks (gitpod.HookRelay), at
// gitpod.RelayPrefix with [git_pods] ENABLED: only hook routes, only with a valid relay token, and only for a repository on the token's share.
func GitPodRelayRoutes() *web.Route {
	r := web.NewRoute()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !setting.GitPods.Enabled {
				http.NotFound(w, req)
				return
			}
			token, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
			share, err := gitpod.VerifyRelayToken(token, time.Now())
			if err != nil {
				log.Warn("Git pod relay: refused a call to %s: %v", req.URL.Path, err)
				http.Error(w, "invalid token", http.StatusUnauthorized)
				return
			}
			// the escaped path: a branch name may hold an escaped "/"
			_, rest, _ := strings.Cut(req.URL.EscapedPath(), gitpod.RelayPrefix)
			m := gitPodHookPath.FindStringSubmatch(rest)
			if m == nil {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			id, _ := strconv.ParseInt(m[1]+m[2], 10, 64)
			repo, err := repo_model.GetRepositoryByID(req.Context(), id)
			if err != nil || repo.StorageShare != share {
				log.Warn("Git pod relay: refused a call of %s for repository %d", share, id)
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			req.Header.Del("Authorization")
			req.Body = http.MaxBytesReader(w, req.Body, maxGitPodHookBody)
			next.ServeHTTP(w, req)
		})
	})
	r.Mount("/", Routes())
	return r
}
