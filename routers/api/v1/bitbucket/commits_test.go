// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLog(t *testing.T) {
	head := "1111111111111111111111111111111111111111"
	parent := "2222222222222222222222222222222222222222"
	out := head + "\n" + parent + "\nAna\nana@example.com\n1700000000\nBo\nbo@example.com\n1700000060\nSubject\n\nBody\x1e with\x1f odd bytes\n\x00" +
		parent + "\n\nAna\nana@example.com\n1600000000\nAna\nana@example.com\n1600000000\nroot\n\x00"
	commits, err := parseLog(out)
	require.NoError(t, err)
	require.Len(t, commits, 2)
	assert.Equal(t, &Commit{
		ID: head, DisplayID: "11111111111",
		Author: Person{Name: "Ana", EmailAddress: "ana@example.com"}, AuthorTimestamp: 1700000000000,
		Committer: Person{Name: "Bo", EmailAddress: "bo@example.com"}, CommitterTimestamp: 1700000060000,
		Message: "Subject\n\nBody\x1e with\x1f odd bytes",
		Parents: []MinimalCommit{{ID: parent, DisplayID: "22222222222"}},
	}, commits[0])
	assert.Empty(t, commits[1].Parents)
	assert.Equal(t, "root", commits[1].Message)

	_, err = parseLog("short\nrecord\x00")
	require.Error(t, err)
	commits, err = parseLog("")
	require.NoError(t, err)
	assert.Empty(t, commits)
}
