// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"net/http"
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

// Only what the pre-receive hook itself answered as a refusal is a 403 (413 for the quota) of the ref update.
func TestPushRefusal(t *testing.T) {
	hook := func(message string) error {
		return &git.ErrPushRejected{StdErr: "remote: \nremote: Forgejo: " + message + "\nTo /repo\n ! [remote rejected] x -> v1 (pre-receive hook declined)\n"}
	}
	for message, want := range map[string]int{
		"Tag v1 is protected": http.StatusForbidden,
		"push rule: branch name \"x\" does not match \"^ok-\"": http.StatusForbidden,
		"Quota exceeded": http.StatusRequestEntityTooLarge,
		// the hook failed
		"Internal Server Error (no specific error)": 0,
		"Error checking user quota":                 0,
		"missing repository ID":                     0,
		"Rejecting changes as Forgejo environment not set.\nIf you are pushing over SSH you ...": 0,
		"Unable to measure the repository":                             0,
		"Unable to check the push: this is not a snippet's repository": 0,
		"Protocol: format error":                                       0,
	} {
		status, got := pushRefusal(hook(message))
		assert.Equal(t, want, status, message)
		if want != 0 {
			assert.Equal(t, message, got)
		} else {
			assert.Empty(t, got, message)
		}
	}

	for name, err := range map[string]error{
		"lock":         &git.ErrPushRejected{StdErr: "remote: error: cannot lock ref 'refs/heads/x': is at 1 but expected 2\n ! [remote rejected] x -> x (failed to update ref)\n"},
		"other output": &git.ErrPushRejected{StdErr: "remote: fatal: unable to write: disk full\n"},
		"no message":   &git.ErrPushRejected{StdErr: " ! [remote rejected] x -> x (pre-receive hook declined)\n"},
		"other":        errors.New("Forgejo: Tag v1 is protected"),
	} {
		status, _ := pushRefusal(err)
		assert.Zero(t, status, name)
	}
}
