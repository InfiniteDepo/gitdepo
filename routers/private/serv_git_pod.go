// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	"forgejo.org/modules/repostorage"
	"forgejo.org/services/context"
	"forgejo.org/services/gitpods"
)

// sshGitPodService is the git service of a serv verb that runs in a Git pod ("" for git-lfs-authenticate).
func sshGitPodService(verb string) string {
	if service := strings.TrimPrefix(verb, "git-"); slices.Contains(gitpod.SSHServices, service) {
		return service
	}
	return ""
}

// wakeSSHGitPod is the last step of ServCommand for a git command on a routed share, after every check: it wakes the
// share's Git pods when they were scaled to zero (before serv takes a slot or a lock, as for git over HTTP) and
// reports whether git will run in them. A wake that fails is answered 503 with gitpod.UnavailableMessage.
func wakeSSHGitPod(ctx *context.PrivateContext, repo *repo_model.Repository) (inPod, ok bool) {
	if !gitpod.Routed(repo.StorageShare) || sshGitPodService(ctx.FormString("verb")) == "" {
		return false, true
	}
	inPod, done, err := gitpods.Use(ctx, repo.StorageShare)
	done()
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("Git pod of %s: %v", repo.StorageShare, err)
			ctx.JSON(http.StatusServiceUnavailable, private.Response{UserMsg: gitpod.UnavailableMessage})
		}
		return false, false
	}
	return inPod, true
}

// ServGitPod runs the git command of `forgejo serv` (the verb, on the repository or its wiki) in the Git pod of the
// repository's share, after serv took its slot and, for a push, the write lock: the body is git's stdin, the answer
// git's stdout as it comes, both at once, with git's exit code and the end of its stderr as trailers
// (gitpod.ExitTrailer, gitpod.StderrTrailer). It answers 204 at once when git runs in serv as before (the share isn't
// routed or has no Git pods now), and 503 with gitpod.UnavailableMessage when the pod can't be reached. The request
// counts as the share's git activity while it runs, so the pod isn't scaled down under it; serv ending it (the SSH
// session ended) stops git in the pod.
func ServGitPod(ctx *context.PrivateContext) {
	// first: else an answer before the body was read (204, 503) would wait for the body, which serv sends only after
	// the answer
	rc := http.NewResponseController(ctx.Resp)
	if err := rc.EnableFullDuplex(); err != nil {
		log.Error("ServGitPod: full duplex: %v", err)
		ctx.JSON(http.StatusInternalServerError, private.Response{Err: err.Error()})
		return
	}
	service := sshGitPodService(ctx.FormString("verb"))
	if service == "" {
		ctx.JSON(http.StatusBadRequest, private.Response{Err: "not a git command of a Git pod"})
		return
	}
	repo, err := repo_model.GetRepositoryByID(ctx, ctx.ParamsInt64(":repoid"))
	if err != nil {
		if repo_model.IsErrRepoNotExist(err) {
			ctx.JSON(http.StatusNotFound, private.Response{UserMsg: "The repository does not exist"})
			return
		}
		log.Error("ServGitPod: %v", err)
		ctx.JSON(http.StatusInternalServerError, private.Response{Err: err.Error()})
		return
	}
	if !gitpod.Routed(repo.StorageShare) {
		ctx.Status(http.StatusNoContent)
		return
	}
	inPod, done, err := gitpods.Use(ctx, repo.StorageShare)
	defer done()
	if err == nil && !inPod {
		ctx.Status(http.StatusNoContent)
		return
	}
	folder := repo.StorageFolder
	if ctx.FormBool("wiki") {
		folder = repostorage.WikiPath(folder)
	}
	var session *gitpod.SSHSession
	if err == nil {
		session, err = gitpod.StartSSH(ctx, repo.StorageShare, folder, service, gitpod.DecodeEnv(ctx.Req.Header.Get(private.GitPodEnvHeader)), ctx.Req.Body)
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("Git pod of %s: %v", repo.StorageShare, err)
			if errors.Is(err, gitpod.ErrUnavailable) {
				ctx.JSON(http.StatusServiceUnavailable, private.Response{UserMsg: gitpod.UnavailableMessage})
			} else {
				ctx.JSON(http.StatusInternalServerError, private.Response{Err: err.Error()})
			}
		}
		return
	}
	ctx.Resp.Header().Set("Trailer", gitpod.ExitTrailer+", "+gitpod.StderrTrailer)
	ctx.Resp.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	exit, stderr, err := session.Wait(gitpod.FlushWriter{W: ctx.Resp, RC: rc})
	if err != nil {
		if ctx.Err() == nil {
			log.Error("ServGitPod: %s in the Git pod of %s: %v", service, repo.StorageShare, err)
		}
		return // no exit code: serv fails
	}
	ctx.Resp.Header().Set(gitpod.ExitTrailer, strconv.Itoa(exit))
	ctx.Resp.Header().Set(gitpod.StderrTrailer, url.QueryEscape(stderr))
}
