// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

// env keys for git hooks need
const (
	EnvRepoName          = "GITEA_REPO_NAME"
	EnvRepoUsername      = "GITEA_REPO_USER_NAME"
	EnvRepoID            = "GITEA_REPO_ID"
	EnvRepoIsWiki        = "GITEA_REPO_IS_WIKI"
	EnvPusherName        = "GITEA_PUSHER_NAME"
	EnvPusherEmail       = "GITEA_PUSHER_EMAIL"
	EnvPusherID          = "GITEA_PUSHER_ID"
	EnvKeyID             = "GITEA_KEY_ID"               // public key ID
	EnvDeployPublicKeyID = "GITEA_DEPLOY_PUBLIC_KEY_ID" // public key ID of the deploy key in use
	EnvPRID              = "GITEA_PR_ID"
	EnvMergeForwardPRID  = "GITEA_MERGE_FORWARD_PR_ID" // the merged pull request a merge forward step carries, checked again by the hook
	EnvPushTrigger       = "GITEA_PUSH_TRIGGER"
	EnvIsInternal        = "GITEA_INTERNAL_PUSH"
	EnvSnippetLimits     = "GITDEPO_SNIPPET_LIMITS" // "<max size>:<max files>" of a push to a snippet; it can only lower [snippets]
	EnvAppURL            = "GITEA_ROOT_URL"
	EnvActionTaskID      = "GITEA_ACTION_TASK_ID"
	EnvAuditCredential   = "GITEA_AUDIT_CREDENTIAL" // <type>:<id> of the credential that pushes, checked again by the hook
	EnvAuditIP           = "GITEA_AUDIT_IP"
	EnvAuditRequestID    = "GITEA_AUDIT_REQUEST_ID"
	EnvAuditSudoBy       = "GITEA_AUDIT_SUDO_BY" // ID of the admin who pushes with API sudo, "" otherwise; checked again by the hook
)

type PushTrigger string

const (
	PushTriggerPRMergeToBase    PushTrigger = "pr-merge-to-base"
	PushTriggerPRUpdateWithBase PushTrigger = "pr-update-with-base"
	PushTriggerWeb              PushTrigger = "web" // any other push the server makes, e.g. the web editor
	PushTriggerMergeQueue       PushTrigger = "merge-queue"
)
