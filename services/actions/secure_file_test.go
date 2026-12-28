// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/perm"
	"forgejo.org/models/unit"
	actions_module "forgejo.org/modules/actions"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecureFilesJob(t *testing.T) {
	for _, tc := range []struct {
		name  string
		run   actions_model.ActionRun
		perms string
		want  bool
	}{
		{"push", actions_model.ActionRun{TriggerEvent: "push"}, "", true},
		{"pull request from the repository", actions_model.ActionRun{TriggerEvent: actions_module.GithubEventPullRequest}, "", true},
		{"pull request from a fork", actions_model.ActionRun{TriggerEvent: actions_module.GithubEventPullRequest, IsForkPullRequest: true}, "", false},
		{"pull_request_target from a fork", actions_model.ActionRun{TriggerEvent: actions_module.GithubEventPullRequestTarget, IsForkPullRequest: true}, "", true},
		// a `permissions:` block must grant secure-files (also the mask hand-off, which exposes them in the secrets context)
		{"secure-files read", actions_model.ActionRun{TriggerEvent: "push"}, actions_model.TokenPermissions{actions_model.TokenSecureFiles: perm.AccessModeRead}.Encode(), true},
		{"block without secure-files", actions_model.ActionRun{TriggerEvent: "push"}, actions_model.TokenPermissions{unit.TypeCode: perm.AccessModeWrite}.Encode(), false},
		{"secure-files none", actions_model.ActionRun{TriggerEvent: "push"}, actions_model.TokenPermissions{}.Encode(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := SecureFilesJob(&actions_model.ActionTask{TokenPermissions: tc.perms}, &actions_model.ActionRunJob{Run: &tc.run})
			require.NoError(t, err)
			assert.Equal(t, tc.want, ok)
		})
	}
}
