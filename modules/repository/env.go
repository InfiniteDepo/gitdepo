// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	audit_model "forgejo.org/models/audit"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
)

// AuditEnv is the hook environment that tells the audit log who pushes. All four keys are always set, and callers
// append them after the inherited environment, so that a value inherited from the server's own environment never
// wins.
func AuditEnv(credential, ip, requestID, sudoBy string) []string {
	return []string{private.EnvAuditCredential + "=" + credential, private.EnvAuditIP + "=" + ip, private.EnvAuditRequestID + "=" + requestID, private.EnvAuditSudoBy + "=" + sudoBy}
}

// AuditEnvironment is AuditEnv for the audit actor of ctx; empty values without one.
func AuditEnvironment(ctx context.Context) []string {
	a := audit_model.ActorFromContext(ctx)
	if a == nil {
		return AuditEnv("", "", "", "")
	}
	sudoBy := ""
	if a.SudoByID != 0 {
		sudoBy = strconv.FormatInt(a.SudoByID, 10)
	}
	return AuditEnv(a.Credential.Type+":"+strconv.FormatInt(a.Credential.ID, 10), a.IP, a.RequestID, sudoBy)
}

// InternalPushingEnvironment returns an os environment to switch off hooks on push
// It is recommended to avoid using this unless you are pushing within a transaction
// or if you absolutely are sure that post-receive and pre-receive will do nothing
// We provide the full pushing-environment for other hook providers
func InternalPushingEnvironment(ctx context.Context, doer *user_model.User, repo *repo_model.Repository) []string {
	return append(PushingEnvironment(ctx, doer, repo),
		private.EnvIsInternal+"=true",
	)
}

// PushingEnvironment returns an os environment to allow hooks to work on push
func PushingEnvironment(ctx context.Context, doer *user_model.User, repo *repo_model.Repository) []string {
	return FullPushingEnvironment(ctx, doer, doer, repo, repo.Name, 0)
}

// FullPushingEnvironment returns an os environment to allow hooks to work on push
func FullPushingEnvironment(ctx context.Context, author, committer *user_model.User, repo *repo_model.Repository, repoName string, prID int64) []string {
	isWiki := "false"
	if strings.HasSuffix(repoName, ".wiki") {
		isWiki = "true"
	}

	authorSig := author.NewGitSig()
	committerSig := committer.NewGitSig()

	environ := append(os.Environ(),
		"GIT_AUTHOR_NAME="+authorSig.Name,
		"GIT_AUTHOR_EMAIL="+authorSig.Email,
		"GIT_COMMITTER_NAME="+committerSig.Name,
		"GIT_COMMITTER_EMAIL="+committerSig.Email,
		private.EnvRepoName+"="+repoName,
		private.EnvRepoUsername+"="+repo.OwnerName,
		private.EnvRepoIsWiki+"="+isWiki,
		private.EnvPusherName+"="+committer.Name,
		private.EnvPusherID+"="+fmt.Sprintf("%d", committer.ID),
		private.EnvRepoID+"="+fmt.Sprintf("%d", repo.ID),
		private.EnvPRID+"="+fmt.Sprintf("%d", prID),
		private.EnvAppURL+"="+setting.AppURL,
		"SSH_ORIGINAL_COMMAND=gitea-internal",
		private.EnvPushTrigger+"="+string(private.PushTriggerWeb), // a merge appends its own
	)
	environ = append(environ, AuditEnvironment(ctx)...)

	if !committer.KeepEmailPrivate {
		environ = append(environ, private.EnvPusherEmail+"="+committer.Email)
	}

	return environ
}
