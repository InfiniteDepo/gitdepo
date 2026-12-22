// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"bufio"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRawDiff(t *testing.T) {
	a, b, z := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("0", 40)
	out := ":100644 100755 " + a + " " + b + " M\x00bin/run.sh\x00" +
		":100644 100644 " + a + " " + b + " R087\x00old name.txt\x00docs/new name.txt\x00" +
		":000000 160000 " + z + " " + b + " A\x00vendor/lib\x00" +
		":100644 000000 " + a + " " + z + " D\x00gone\x00"
	changes, err := readRawDiff(strings.NewReader(out), 0, 10)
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

	// a page reads only what it needs
	page, err := readRawDiff(strings.NewReader(out), 1, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"MOVE", "ADD"}, []string{page[0].Type, page[1].Type})
	page, err = readRawDiff(io.MultiReader(strings.NewReader(out), iotest.ErrReader(errors.New("not read"))), 0, 4)
	require.NoError(t, err)
	assert.Len(t, page, 4)

	empty, err := readRawDiff(strings.NewReader(""), 0, 10)
	require.NoError(t, err)
	assert.Empty(t, empty)
	_, err = readRawDiff(strings.NewReader(":100644 100644 "+a+" "+b+" R100\x00only-one\x00"), 0, 10)
	require.Error(t, err)
	_, err = readRawDiff(strings.NewReader(":100644 100644 "+a+" "+b+" M\x00no-end"), 0, 10)
	assert.Error(t, err)
}

func TestDiffLimiter(t *testing.T) {
	file := func(name string, lines int) string {
		s := "diff --git a/" + name + " b/" + name + "\n--- a/" + name + "\n+++ b/" + name + "\n@@ -1,0 +1," + strconv.Itoa(lines) + " @@\n"
		return s + strings.Repeat("+x\n", lines)
	}
	patch := file("a", 3) + file("b", 3) + file("c", 3)
	read := func(maxLines, maxFiles int) (string, *diffLimiter) {
		l := &diffLimiter{r: bufio.NewReaderSize(strings.NewReader(patch), 16), maxLines: maxLines, maxFiles: maxFiles}
		out, err := io.ReadAll(l)
		require.NoError(t, err)
		return string(out), l
	}
	out, l := read(100, 100)
	assert.Equal(t, patch, out)
	assert.False(t, l.cut)

	// the file cap ends the patch before the next file
	out, l = read(100, 2)
	assert.Equal(t, file("a", 3)+file("b", 3), out)
	assert.True(t, l.cut)
	assert.False(t, l.cutInFile)

	// the line cap ends it inside a file, also with lines longer than the read buffer
	out, l = read(9, 100)
	assert.Equal(t, file("a", 3)+strings.Join(strings.SplitAfter(file("b", 3), "\n")[:2], ""), out)
	assert.True(t, l.cut)
	assert.True(t, l.cutInFile)
}
