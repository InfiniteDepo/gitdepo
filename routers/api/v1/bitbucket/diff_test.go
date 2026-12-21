// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRawDiff(t *testing.T) {
	a, b, z := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("0", 40)
	out := ":100644 100755 " + a + " " + b + " M\x00bin/run.sh\x00" +
		":100644 100644 " + a + " " + b + " R087\x00old name.txt\x00docs/new name.txt\x00" +
		":000000 160000 " + z + " " + b + " A\x00vendor/lib\x00" +
		":100644 000000 " + a + " " + z + " D\x00gone\x00"
	changes, err := parseRawDiff(out)
	require.NoError(t, err)
	require.Len(t, changes, 4)

	assert.Equal(t, "MODIFY", changes[0].Type)
	assert.True(t, changes[0].Executable)
	assert.False(t, changes[0].SrcExecutable)
	assert.Equal(t, &Path{Components: []string{"bin", "run.sh"}, Parent: "bin", Name: "run.sh", Extension: "sh", ToString: "bin/run.sh"}, changes[0].Path)
	assert.Equal(t, -1, changes[0].PercentUnchanged)

	assert.Equal(t, "MOVE", changes[1].Type)
	assert.Equal(t, 87, changes[1].PercentUnchanged)
	assert.Equal(t, "old name.txt", changes[1].SrcPath.ToString)
	assert.Equal(t, "docs/new name.txt", changes[1].Path.ToString)
	assert.Equal(t, a, changes[1].FromContentID)
	assert.Equal(t, b, changes[1].ContentID)

	assert.Equal(t, "ADD", changes[2].Type)
	assert.Equal(t, "SUBMODULE", changes[2].NodeType)
	assert.Equal(t, "DELETE", changes[3].Type)
	assert.Empty(t, changes[3].Path.Extension)

	empty, err := parseRawDiff("")
	require.NoError(t, err)
	assert.Empty(t, empty)
	_, err = parseRawDiff(":100644 100644 " + a + " " + b + " R100\x00only-one\x00")
	assert.Error(t, err)
}
