// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mailer

import (
	"strings"
	"testing"

	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSendBackupNotification(t *testing.T) {
	defer MockMailSettings(nil)()
	var sent []*Message
	defer test.MockVariableValue(&SendSync, func(msg *Message) error {
		sent = append(sent, msg)
		return nil
	})()

	m := BackupMail{
		Event: "backup.failed", Instance: "https://git.example.com", Policy: "nightly-<platform>", Status: "failed",
		RunURL: "https://git.example.com/-/admin/backups/runs/1842", StartedAt: "2026-10-04T02:00:00Z",
		ReposTotal: 42, ReposSucceeded: 40, ReposFailed: 2,
	}
	for range maxBackupFailuresListed + 2 {
		m.Failures = append(m.Failures, BackupMailFailure{Repo: "payments/ledger", Stage: "upload", Error: "storage: 403"})
	}
	require.NoError(t, SendBackupNotification("ops@example.com", m))
	require.Len(t, sent, 1)
	msg := sent[0]
	assert.Equal(t, "ops@example.com", msg.To)
	assert.Equal(t, "Backup notification backup.failed: nightly-<platform>", msg.Subject)
	assert.Contains(t, msg.Body, "nightly-&lt;platform&gt;")
	assert.Contains(t, msg.Body, "42 in total, 40 backed up, 2 failed")
	assert.Contains(t, msg.Body, `href="https://git.example.com/-/admin/backups/runs/1842"`)
	assert.Contains(t, msg.Body, "and 2 more")
	assert.Equal(t, maxBackupFailuresListed, strings.Count(msg.Body, "<code>payments/ledger</code>"))
}
