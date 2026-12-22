// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later
package git

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckIfDiffDiffers(t *testing.T) {
	tmpDir := t.TempDir()

	err := InitRepository(t.Context(), tmpDir, false, Sha1ObjectFormat.Name())
	require.NoError(t, err)

	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main").Run(&RunOpts{Dir: tmpDir}))

	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("aaa"), 0o600))
	require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
	require.NoError(t, NewCommand(t.Context(), "commit", "-m", "initial commit").Run(&RunOpts{Dir: tmpDir}))

	t.Run("Simple fast-forward", func(t *testing.T) {
		// Check that A--B--C, where A is the base branch.

		t.Run("Different diff", func(t *testing.T) {
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "a-1", "main").Run(&RunOpts{Dir: tmpDir}))

			// B commit
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "a-2").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("ccc"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main", "a-1", "a-2", nil)
			require.NoError(t, err)
			assert.True(t, changed)
		})

		t.Run("Same diff", func(t *testing.T) {
			// Because C is a empty commit, the diff does not differ relative to the
			// base branch.

			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "a-3", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "a-4").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "--allow-empty", "-m", "No changes to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main", "a-3", "a-4", nil)
			require.NoError(t, err)
			assert.False(t, changed)
		})
	})

	t.Run("Merge-base is base reference", func(t *testing.T) {
		//   B
		//  /
		// A
		//  \
		//   C
		t.Run("Different diff", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "b-1", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changed to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "b-2", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("ccc"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changed to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main", "b-1", "b-2", nil)
			require.NoError(t, err)
			assert.True(t, changed)
		})

		t.Run("Same diff", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "b-3", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changed to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "b-4", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changed to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main", "b-3", "b-4", nil)
			require.NoError(t, err)
			assert.False(t, changed)
		})
	})

	t.Run("Merge-base is different", func(t *testing.T) {
		//   B
		//  /
		// A--D
		//     \
		//      C
		// Where D is the base reference.

		// D commit, where A is `main`.
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main-D", "main").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "FUNFACT"), []byte("Smithy was the runner up to be Forgejo's name"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "FUNFACT").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Forgejo history").Run(&RunOpts{Dir: tmpDir}))

		t.Run("Different diff", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "c-1", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "c-2", "main-D").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "FUNFACT"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "FUNFACT").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the funfact").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main-D", "c-1", "c-2", nil)
			require.NoError(t, err)
			assert.True(t, changed)
		})

		t.Run("Same diff", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "c-3", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "c-4", "main-D").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main-D", "c-3", "c-4", nil)
			require.NoError(t, err)
			assert.False(t, changed)
		})
	})

	t.Run("Merge commit", func(t *testing.T) {
		//   B
		//  /
		// A - D
		//      \
		//       C
		//
		// From B, it merges D where E is the merge commit :
		//   B---E
		//  /   /
		// A---D
		//      \
		//       C

		t.Run("Different diff", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "d-1", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))
			// E commit
			require.NoError(t, NewCommand(t.Context(), "merge", "--no-ff", "main-D").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "d-2", "main-D").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "FUNFACT"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "FUNFACT").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the funfact").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main-D", "d-1", "d-2", nil)
			require.NoError(t, err)
			assert.True(t, changed)
		})

		t.Run("Same diff", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "d-3", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))
			// Merges D.
			require.NoError(t, NewCommand(t.Context(), "merge", "--no-ff", "main-D").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "d-4", "main-D").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main-D", "d-3", "d-4", nil)
			require.NoError(t, err)
			assert.False(t, changed)
		})
	})

	t.Run("Non-typical rebase", func(t *testing.T) {
		//   B
		//  /
		// A--D
		//     \
		//      C
		// Where D is the base reference.
		// B was rebased onto D, which produced C.
		// B and D made the same change to same file.

		// D commit.
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main-D-2", "main").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "FUNFACT"), []byte("Smithy was the runner up to be Forgejo's name"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("ccc"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "FUNFACT", "README").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Forgejo history").Run(&RunOpts{Dir: tmpDir}))

		// B commit
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "e-1", "main").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "CONTACT"), []byte("@example.com"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("ccc"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "README", "CONTACT").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the contact and README").Run(&RunOpts{Dir: tmpDir}))

		// C commit
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "e-2").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "rebase", "main-D-2").Run(&RunOpts{Dir: tmpDir}))

		// The diff no longer shows the change made to `README`, but replaying B onto D gives exactly C: the pull request
		// still makes the reviewed changes.
		changed, err := checkIfDiffDiffers(t, gitRepo, "main-D-2", "e-1", "e-2", nil)
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("Directory", func(t *testing.T) {
		//   B
		//  /
		// A
		//  \
		//   C
		t.Run("Same directory", func(t *testing.T) {
			t.Run("Different diff", func(t *testing.T) {
				// B commit
				require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-1", "main").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "docs"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "docs", "README"), []byte("bbb"), 0o600))
				require.NoError(t, NewCommand(t.Context(), "add", "docs/README").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changed to the README").Run(&RunOpts{Dir: tmpDir}))

				// C commit
				require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-2", "main").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "docs"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "docs", "README"), []byte("ccc"), 0o600))
				require.NoError(t, NewCommand(t.Context(), "add", "docs/README").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changed to the README").Run(&RunOpts{Dir: tmpDir}))

				changed, err := checkIfDiffDiffers(t, gitRepo, "main", "f-1", "f-2", nil)
				require.NoError(t, err)
				assert.True(t, changed)
			})

			t.Run("Same diff", func(t *testing.T) {
				// B commit
				require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-3", "main").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "docs"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "docs", "README"), []byte("bbb"), 0o600))
				require.NoError(t, NewCommand(t.Context(), "add", "docs/README").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changed to the README").Run(&RunOpts{Dir: tmpDir}))

				// C commit
				require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-4", "main").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "docs"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "docs", "README"), []byte("bbb"), 0o600))
				require.NoError(t, NewCommand(t.Context(), "add", "docs/README").Run(&RunOpts{Dir: tmpDir}))
				require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

				changed, err := checkIfDiffDiffers(t, gitRepo, "main", "f-3", "f-4", nil)
				require.NoError(t, err)
				assert.False(t, changed)
			})
		})

		t.Run("Different directory", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-5", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "docs"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "docs", "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "docs/README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-6", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "documentation"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "documentation", "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "documentation/README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main", "f-5", "f-6", nil)
			require.NoError(t, err)
			assert.True(t, changed)
		})

		t.Run("Directory and file", func(t *testing.T) {
			// B commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-7", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "docs"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "docs", "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "docs/README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			// C commit
			require.NoError(t, NewCommand(t.Context(), "switch", "-c", "f-8", "main").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "README"), []byte("bbb"), 0o600))
			require.NoError(t, NewCommand(t.Context(), "add", "README").Run(&RunOpts{Dir: tmpDir}))
			require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Changes to the README").Run(&RunOpts{Dir: tmpDir}))

			changed, err := checkIfDiffDiffers(t, gitRepo, "main", "f-7", "f-8", nil)
			require.NoError(t, err)
			assert.True(t, changed)
		})
	})

	t.Run("Rebase", func(t *testing.T) {
		//   B
		//  /
		// A--D
		//     \
		//      C
		// Where D is the base reference.
		// B was rebased onto D, which produced C.
		// B and D made different (non conflicting) changes to same file.

		// A commit
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main-3", "main").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "REBASE"), bytes.Repeat([]byte{'b', 'b', 'b', '\n'}, 100), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "REBASE").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Rebasing is fun").Run(&RunOpts{Dir: tmpDir}))

		// B commit
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "g-1", "main-3").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "REBASE"), append(bytes.Repeat([]byte{'b', 'b', 'b', '\n'}, 100), 'a', 'a', 'a'), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "REBASE").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Rebasing is fun").Run(&RunOpts{Dir: tmpDir}))

		// D commit
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "g-2", "main-3").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "REBASE"), append([]byte{'a', 'a', 'a'}, bytes.Repeat([]byte{'b', 'b', 'b', '\n'}, 99)...), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "REBASE").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Rebasing is fun").Run(&RunOpts{Dir: tmpDir}))

		// C commit
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "g-3", "g-1").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "rebase", "g-2").Run(&RunOpts{Dir: tmpDir}))

		// a clean rebase is the reviewed change replayed onto D
		changed, err := checkIfDiffDiffers(t, gitRepo, "g-2", "g-1", "g-3", nil)
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("Rebasing change not shown", func(t *testing.T) {
		//   B
		//  /
		// A--D
		//     \
		//      C
		// Where D is the base reference.
		// B was rebased onto D, which produced C.
		// B and D made different (non conflicting) changes to same file.

		// A commit
		require.NoError(t, NewCommand(t.Context(), "switch", "--orphan", "main-4").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "A"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "A", "a"), bytes.Repeat([]byte{'A', 'A', 'A', '\n'}, 100), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "A/a").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Just wondering").Run(&RunOpts{Dir: tmpDir}))

		// B commit
		// Changes last line.
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "h-1").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "A", "a"), append(bytes.Repeat([]byte{'A', 'A', 'A', '\n'}, 99), 'B', 'B', 'B', '\n'), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "A/a").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Just wondering").Run(&RunOpts{Dir: tmpDir}))

		// D commit
		// Changes first line.
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "h-2", "main-4").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "A", "a"), append([]byte{'B', 'B', 'B', '\n'}, bytes.Repeat([]byte{'A', 'A', 'A', '\n'}, 99)...), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "A/a").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Just wondering").Run(&RunOpts{Dir: tmpDir}))

		// C commit
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "h-3").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "rebase", "h-2").Run(&RunOpts{Dir: tmpDir}))

		changed, err := checkIfDiffDiffers(t, gitRepo, "h-2", "h-1", "h-3", nil)
		require.NoError(t, err)

		// h-3 is created from h-2, so the rebase does nothing: the pull request lost the change to the last line
		assert.True(t, changed)
	})

	t.Run("Change the base branch also has", func(t *testing.T) {
		//   B--C
		//  /
		// A--D
		// D is the base reference and adds EXTRA, C adds the same EXTRA on top of B. The combined diff of C, B and D
		// shows nothing, but the pull request now adds EXTRA, which goes in once D is reset to A.
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main-5", "main").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "i-1", "main-5").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "REVIEWED"), []byte("ok"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "REVIEWED").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Reviewed").Run(&RunOpts{Dir: tmpDir}))

		require.NoError(t, NewCommand(t.Context(), "switch", "main-5").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "EXTRA"), []byte("not reviewed"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "EXTRA").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Extra").Run(&RunOpts{Dir: tmpDir}))

		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "i-2", "i-1").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "EXTRA"), []byte("not reviewed"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "EXTRA").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Extra").Run(&RunOpts{Dir: tmpDir}))

		changed, err := checkIfDiffDiffers(t, gitRepo, "main-5", "i-1", "i-2", nil)
		require.NoError(t, err)
		assert.True(t, changed)

		// merging the base branch into the head keeps the reviewed changes
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "i-3", "i-1").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "merge", "--no-edit", "main-5").Run(&RunOpts{Dir: tmpDir}))
		changed, err = checkIfDiffDiffers(t, gitRepo, "main-5", "i-1", "i-3", nil)
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("Line moved", func(t *testing.T) {
		// the same added line in another place is a different change
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "j-1", "main-3").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "REBASE"), append([]byte("return\n"), bytes.Repeat([]byte{'b', 'b', 'b', '\n'}, 100)...), 0o600))
		require.NoError(t, NewCommand(t.Context(), "commit", "-am", "Return").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "j-2", "main-3").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "REBASE"), append(bytes.Repeat([]byte{'b', 'b', 'b', '\n'}, 100), []byte("return\n")...), 0o600))
		require.NoError(t, NewCommand(t.Context(), "commit", "-am", "Return").Run(&RunOpts{Dir: tmpDir}))

		changed, err := checkIfDiffDiffers(t, gitRepo, "main-3", "j-1", "j-2", nil)
		require.NoError(t, err)
		assert.True(t, changed)
	})

	t.Run("Tree equal over a different merge base", func(t *testing.T) {
		// A review of Y saw only EVIL's absence: its diff over M1 (which already has EVIL) adds OWN.
		// Z has the same tree as Y, but its merge base M2 lacks EVIL, so Z's diff adds OWN and EVIL.
		// Comparing the two heads alone reads "no change" because the trees are equal; comparing each
		// head to its own merge base must report a change.
		require.NoError(t, NewCommand(t.Context(), "switch", "--orphan", "k-A").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "BASE"), []byte("base"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "BASE").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "A").Run(&RunOpts{Dir: tmpDir})) // M2 = A

		// M1 = A + EVIL (the merge base the review was made against)
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "k-M1", "k-A").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "EVIL"), []byte("evil"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "EVIL").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "M1").Run(&RunOpts{Dir: tmpDir}))

		// Y = M1 + OWN, reviewed over M1: its diff is only OWN
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "k-Y", "k-M1").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "OWN"), []byte("own"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "OWN").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Y").Run(&RunOpts{Dir: tmpDir}))

		// Z = A + OWN + EVIL, same tree as Y but EVIL is now the pull request's own content
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "k-Z", "k-A").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "OWN"), []byte("own"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "EVIL"), []byte("evil"), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add", "OWN", "EVIL").Run(&RunOpts{Dir: tmpDir}))
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "Z").Run(&RunOpts{Dir: tmpDir}))

		yTree, _, treeErr := NewCommand(t.Context(), "rev-parse").AddDynamicArguments("k-Y^{tree}", "k-Z^{tree}").RunStdString(&RunOpts{Dir: tmpDir})
		require.NoError(t, treeErr)
		f := strings.Fields(yTree)
		require.Len(t, f, 2)
		require.Equal(t, f[0], f[1], "Y and Z must have the same tree for this test to be meaningful")

		changed, err := gitRepo.CheckIfDiffDiffers("k-M1", "k-Y", "k-A", "k-Z", nil)
		require.NoError(t, err)
		assert.True(t, changed)
	})
}

// checkIfDiffDiffers compares the diffs of oldCommitID and newCommitID, each from its merge base with base.
func checkIfDiffDiffers(t *testing.T, gitRepo *Repository, base, oldCommitID, newCommitID string, env []string) (bool, error) {
	t.Helper()
	oldMergeBase, err := gitRepo.GetMergeBaseSimple(base, oldCommitID)
	require.NoError(t, err)
	newMergeBase, err := gitRepo.GetMergeBaseSimple(base, newCommitID)
	require.NoError(t, err)
	return gitRepo.CheckIfDiffDiffers(oldMergeBase, oldCommitID, newMergeBase, newCommitID, env)
}

func TestRescopedCommits(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, InitRepository(t.Context(), tmpDir, false, Sha1ObjectFormat.Name()))
	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	switchTo := func(branch, start string) {
		t.Helper()
		require.NoError(t, NewCommand(t.Context(), "switch", "-C").AddDynamicArguments(branch, start).Run(&RunOpts{Dir: tmpDir}))
	}
	commit := func(msg string) string {
		t.Helper()
		require.NoError(t, NewCommand(t.Context(), "commit", "--allow-empty", "-m").AddDynamicArguments(msg).Run(&RunOpts{Dir: tmpDir}))
		id, err := gitRepo.GetRefCommitID("HEAD")
		require.NoError(t, err)
		return id
	}

	require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main").Run(&RunOpts{Dir: tmpDir}))
	base := commit("base")
	switchTo("feature", base)
	a := commit("a")
	b := commit("b")
	c := commit("c")
	switchTo("main", base)
	main2 := commit("main moved")
	// force push: the feature branch is rebuilt from a, dropping b and c and adding d and e
	switchTo("feature2", a)
	d := commit("d")
	e := commit("e")

	t.Run("Force push", func(t *testing.T) {
		added, removed, more, err := gitRepo.RescopedCommits(c, e, "main", 10, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{d, e}, added)
		assert.Equal(t, []string{b, c}, removed)
		assert.False(t, more)
	})

	t.Run("Base commits are left out", func(t *testing.T) {
		// a rebase onto main: the commits of main are no commits of the pull request
		switchTo("rebased", main2)
		a2 := commit("a")
		added, removed, more, err := gitRepo.RescopedCommits(c, a2, "main", 10, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{a2}, added)
		assert.Equal(t, []string{a, b, c}, removed)
		assert.False(t, more)
	})

	t.Run("Limit keeps the newest", func(t *testing.T) {
		added, removed, more, err := gitRepo.RescopedCommits(base, c, "", 2, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{b, c}, added)
		assert.Empty(t, removed)
		assert.True(t, more)
	})

	t.Run("Target moves", func(t *testing.T) {
		// the pull request feature (a, b, c) into main (base): main takes a and b
		added, removed, more, err := gitRepo.TargetRescopedCommits(c, base, b, 10, nil)
		require.NoError(t, err)
		assert.Empty(t, added)
		assert.Equal(t, []string{a, b}, removed)
		assert.False(t, more)

		// and a force push gives them back
		added, removed, _, err = gitRepo.TargetRescopedCommits(c, b, base, 10, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{a, b}, added)
		assert.Empty(t, removed)

		// a move that shares nothing more with the head changes nothing
		added, removed, _, err = gitRepo.TargetRescopedCommits(c, base, main2, 10, nil)
		require.NoError(t, err)
		assert.Empty(t, added)
		assert.Empty(t, removed)
	})

	t.Run("Merge base moves", func(t *testing.T) {
		// the target took a and b: they leave the pull request, nothing is added
		added, removed, _, err := gitRepo.RescopedCommits(base, b, "", 10, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{a, b}, added)
		assert.Empty(t, removed)
		added, removed, _, err = gitRepo.RescopedCommits(b, base, "", 10, nil)
		require.NoError(t, err)
		assert.Empty(t, added)
		assert.Equal(t, []string{a, b}, removed)
	})
}

func TestDiffDiffersPaths(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, InitRepository(t.Context(), tmpDir, false, Sha1ObjectFormat.Name()))
	gitRepo, err := openRepositoryWithDefaultContext(tmpDir)
	require.NoError(t, err)
	defer gitRepo.Close()

	write := func(name, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(tmpDir, name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, name), []byte(content), 0o600))
		require.NoError(t, NewCommand(t.Context(), "add").AddDynamicArguments(name).Run(&RunOpts{Dir: tmpDir}))
	}
	commit := func() string {
		t.Helper()
		require.NoError(t, NewCommand(t.Context(), "commit", "-m", "x").Run(&RunOpts{Dir: tmpDir}))
		id, err := gitRepo.GetRefCommitID("HEAD")
		require.NoError(t, err)
		return id
	}

	require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main").Run(&RunOpts{Dir: tmpDir}))
	write("a.txt", "a")
	write("docs/b.md", "b")
	base := commit()

	require.NoError(t, NewCommand(t.Context(), "switch", "-c", "feature").Run(&RunOpts{Dir: tmpDir}))
	write("a.txt", "a1")
	reviewed := commit()
	write("docs/b.md", "b1")
	head := commit()

	t.Run("Same merge base", func(t *testing.T) {
		paths, all, err := gitRepo.DiffDiffersPaths(base, reviewed, base, head, nil)
		require.NoError(t, err)
		assert.False(t, all)
		assert.Equal(t, []string{"docs/b.md"}, paths)

		paths, all, err = gitRepo.DiffDiffersPaths(base, head, base, head, nil)
		require.NoError(t, err)
		assert.False(t, all)
		assert.Empty(t, paths)
	})

	t.Run("Rebased onto a new base", func(t *testing.T) {
		if CheckGitVersionAtLeast("2.40") != nil {
			t.Skip("needs merge-tree --merge-base")
		}
		require.NoError(t, NewCommand(t.Context(), "switch", "-c", "main-r").AddDynamicArguments(base).Run(&RunOpts{Dir: tmpDir}))
		write("c.txt", "c")
		newBase := commit()
		write("a.txt", "a1")
		write("docs/b.md", "b1")
		rebased := commit()

		paths, all, err := gitRepo.DiffDiffersPaths(base, head, newBase, rebased, nil)
		require.NoError(t, err)
		assert.False(t, all)
		assert.Empty(t, paths)

		paths, all, err = gitRepo.DiffDiffersPaths(base, reviewed, newBase, rebased, nil)
		require.NoError(t, err)
		assert.False(t, all)
		assert.Equal(t, []string{"docs/b.md"}, paths)
	})

	t.Run("Conflict counts every file", func(t *testing.T) {
		if CheckGitVersionAtLeast("2.40") != nil {
			t.Skip("needs merge-tree --merge-base")
		}
		require.NoError(t, NewCommand(t.Context(), "switch", "main").Run(&RunOpts{Dir: tmpDir}))
		write("a.txt", "a2")
		newBase := commit()
		_, all, err := gitRepo.DiffDiffersPaths(base, reviewed, newBase, head, nil)
		require.NoError(t, err)
		assert.True(t, all)
	})
}
