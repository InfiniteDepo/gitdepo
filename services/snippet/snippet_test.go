// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package snippet

import (
	"strings"
	"testing"
	"time"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidName(t *testing.T) {
	for _, name := range []string{"run.sh", "README", ".env.example", "名前.txt", "a b"} {
		assert.True(t, ValidName(name), name)
	}
	for _, name := range []string{"", ".", "..", ".git", ".GIT", "a/b", `a\b`, "a\nb", "a\x00b", "\xff", strings.Repeat("a", 256)} {
		assert.False(t, ValidName(name), name)
	}
}

func TestValidate(t *testing.T) {
	defer test.MockVariableValue(&setting.Snippets.MaxSize, 10)()
	ok := []File{{Name: "a", Content: "12345"}, {Name: "b", Content: "12345"}}
	require.NoError(t, Validate("title", ok))
	for key, files := range map[string][]File{
		"snippets.error.files":          nil,
		"snippets.error.file_duplicate": {{Name: "a"}, {Name: "A"}},
		"snippets.error.too_large":      {{Name: "a", Content: "123456"}, {Name: "b", Content: "12345"}},
		"snippets.error.file_name":      {{Name: "../a"}},
	} {
		assert.Equal(t, ErrInvalid{key}, Validate("title", files), key)
	}
	assert.Equal(t, ErrInvalid{"snippets.error.title"}, Validate(" ", ok))
	assert.Equal(t, ErrInvalid{"snippets.error.files"}, Validate("t", make([]File, setting.Snippets.MaxFiles+1)))
}

func TestLimitedWriter(t *testing.T) {
	w := &limitedWriter{max: 5}
	n, err := w.Write([]byte("abc"))
	assert.Equal(t, 3, n)
	require.NoError(t, err)
	n, err = w.Write([]byte("defg"))
	assert.Equal(t, 2, n)
	require.ErrorIs(t, err, errDiffTooLarge) // stops git
	assert.Equal(t, "abcde", string(w.buf))
	assert.True(t, w.cut)
}

func TestLockRepoWaitsAtMostLockWait(t *testing.T) {
	defer test.MockVariableValue(&lockWait, 300*time.Millisecond)()
	_, release, err := LockRepo(t.Context(), 42)
	require.NoError(t, err)
	_, _, err = LockRepo(t.Context(), 42)
	require.ErrorIs(t, err, ErrBusy)
	// another snippet isn't held up
	_, other, err := LockRepo(t.Context(), 43)
	require.NoError(t, err)
	other()
	release()
	_, again, err := LockRepo(t.Context(), 42)
	require.NoError(t, err)
	again()
}
