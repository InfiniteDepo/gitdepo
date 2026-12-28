// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"testing"

	"forgejo.org/modules/git"

	"github.com/stretchr/testify/assert"
)

// Only a protected branch refusal of the hook is a 403; other rejected pushes stay errors.
func TestProtectedBranchRefusal(t *testing.T) {
	refused := &git.ErrPushRejected{StdErr: "remote: \nremote: Not allowed to push to protected branch protected-1\nTo /repo\n ! [remote rejected] x -> protected-1 (pre-receive hook declined)\n"}
	assert.Equal(t, "Not allowed to push to protected branch protected-1", ProtectedBranchRefusal(refused))

	for name, err := range map[string]error{
		"lock":       &git.ErrPushRejected{StdErr: "remote: error: cannot lock ref 'refs/heads/x'\n ! [remote rejected] x -> x (failed to update ref)\n"},
		"hook error": &git.ErrPushRejected{StdErr: "remote: Internal API error: connection refused\n"},
		"no message": &git.ErrPushRejected{StdErr: " ! [remote rejected] x -> x (pre-receive hook declined)\n"},
		"other":      errors.New("Not allowed to push to protected branch x"),
	} {
		assert.Empty(t, ProtectedBranchRefusal(err), name)
	}
}

// Only what the pre-receive hook itself answered as a refusal is a 403 of the ref update.
func TestPushRefusal(t *testing.T) {
	refused := &git.ErrPushRejected{StdErr: "remote: \nremote: Forgejo: Tag v1 is protected\nTo /repo\n ! [remote rejected] x -> v1 (pre-receive hook declined)\n"}
	assert.Equal(t, "Tag v1 is protected", pushRefusal(refused))

	for name, err := range map[string]error{
		"lock":         &git.ErrPushRejected{StdErr: "remote: error: cannot lock ref 'refs/heads/x': is at 1 but expected 2\n ! [remote rejected] x -> x (failed to update ref)\n"},
		"hook error":   &git.ErrPushRejected{StdErr: "remote: Forgejo: Internal Server Error (no specific error)\n"},
		"hook failure": &git.ErrPushRejected{StdErr: "remote: Forgejo: Error checking user quota\n"},
		"other output": &git.ErrPushRejected{StdErr: "remote: fatal: unable to write: disk full\n"},
		"no message":   &git.ErrPushRejected{StdErr: " ! [remote rejected] x -> x (pre-receive hook declined)\n"},
		"other":        errors.New("Forgejo: Tag v1 is protected"),
	} {
		assert.Empty(t, pushRefusal(err), name)
	}
}
