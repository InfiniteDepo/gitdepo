// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadLines(t *testing.T) {
	read := func(s string, start, n int) []line {
		lines, err := readLines(strings.NewReader(s), start, n)
		require.NoError(t, err)
		return lines
	}
	assert.Equal(t, []line{{"one"}, {"two"}, {""}, {"four"}}, read("one\r\ntwo\n\nfour", 0, 10))
	assert.Equal(t, []line{{"two"}, {""}}, read("one\ntwo\n\nfour\n", 1, 2))
	assert.Empty(t, read("one\n", 1, 10))
	assert.Empty(t, read("", 0, 10))

	// a long line is cut, and the lines after it are still found
	long := strings.Repeat("x", maxLineBytes+100<<10)
	lines := read("a\n"+long+"\nb", 0, 10)
	require.Len(t, lines, 3)
	assert.Len(t, lines[1].Text, maxLineBytes)
	assert.Equal(t, "b", lines[2].Text)
	assert.Equal(t, []line{{"b"}}, read("a\n"+long+"\nb", 2, 10))
}

func TestToPath(t *testing.T) {
	assert.Equal(t, &Path{Components: []string{}}, toPath(""))
	assert.Equal(t, &Path{Components: []string{".gitignore"}, Name: ".gitignore", ToString: ".gitignore"}, toPath(".gitignore"))
}
