// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ServGitPod sends nothing of serv's stdin before the server took the command, so serv can still run git itself.
func TestGatedReader(t *testing.T) {
	src := strings.NewReader("stdin")
	refused := NewGatedReader(src)
	refused.Decide(false)
	refused.Decide(true) // decided once
	n, err := refused.Read(make([]byte, 8))
	assert.Zero(t, n)
	require.ErrorIs(t, err, io.EOF)
	assert.Equal(t, 5, src.Len(), "nothing read")

	taken := NewGatedReader(src)
	got := make(chan string)
	go func() {
		b, _ := io.ReadAll(taken)
		got <- string(b)
	}()
	taken.Decide(true)
	assert.Equal(t, "stdin", <-got)
}
