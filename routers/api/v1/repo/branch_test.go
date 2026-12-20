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
	assert.Equal(t, "Not allowed to push to protected branch protected-1", protectedBranchRefusal(refused))

	for name, err := range map[string]error{
		"lock":       &git.ErrPushRejected{StdErr: "remote: error: cannot lock ref 'refs/heads/x'\n ! [remote rejected] x -> x (failed to update ref)\n"},
		"hook error": &git.ErrPushRejected{StdErr: "remote: Internal API error: connection refused\n"},
		"no message": &git.ErrPushRejected{StdErr: " ! [remote rejected] x -> x (pre-receive hook declined)\n"},
		"other":      errors.New("Not allowed to push to protected branch x"),
	} {
		assert.Empty(t, protectedBranchRefusal(err), name)
	}
}
