// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"io"
	"os/exec"
	"strings"
	"testing"

	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/require"
)

var testReposDir = "tests/repos/"

func TestVerifyCommits(t *testing.T) {
	unittest.PrepareTestEnv(t)

	gitRepo, err := git.OpenRepository(t.Context(), testReposDir+"repo1_hook_verification")
	defer gitRepo.Close()
	require.NoError(t, err)

	objectFormat, err := gitRepo.GetObjectFormat()
	require.NoError(t, err)

	testCases := []struct {
		base, head string
		verified   bool
	}{
		{"72920278f2f999e3005801e5d5b8ab8139d3641c", "d766f2917716d45be24bfa968b8409544941be32", true},
		{objectFormat.EmptyObjectID().String(), "93eac826f6188f34646cea81bf426aa5ba7d3bfe", true}, // New branch with verified commit
		{"9779d17a04f1e2640583d35703c62460b2d86e0a", "72920278f2f999e3005801e5d5b8ab8139d3641c", false},
		{objectFormat.EmptyObjectID().String(), "9ce3f779ae33f31fce17fac3c512047b75d7498b", false}, // New branch with unverified commit
	}

	for _, tc := range testCases {
		fact := git.PushFact{Kind: git.PushFactRaw, Old: tc.base, New: tc.head}
		if tc.base == objectFormat.EmptyObjectID().String() {
			fact.Old = ""
		}
		err = verifyCommits(t.Context(), fact, gitRepo.Path, func(fact git.PushFact, read func(io.Reader) error) error {
			return fact.Read(t.Context(), gitRepo.Path, nil, read)
		})
		if tc.verified {
			require.NoError(t, err)
		} else {
			require.True(t, isErrUnverifiedCommit(err), "%v", err)
		}
	}
}

// A commit signed with the server's own key from git's config ([repository.signing] SIGNING_KEY = default) counts as
// verified, whether the main instance may read the repository or not.
func TestVerifyCommitsDefaultSigningKey(t *testing.T) {
	unittest.PrepareTestEnv(t)
	defer test.MockVariableValue(&setting.Repository.Signing.Format, "openpgp")()
	defer test.MockVariableValue(&setting.Repository.Signing.SigningKey, "default")()

	t.Setenv("GNUPGHOME", t.TempDir())
	defer func() { _ = exec.Command("gpgconf", "--kill", "gpg-agent").Run() }()
	const email = "server-key@example.com"
	out, err := exec.Command("gpg", "--batch", "--passphrase", "", "--quick-generate-key", "Server <"+email+">", "ed25519", "sign", "never").CombinedOutput()
	require.NoError(t, err, string(out))

	run := func(dir string, args ...string) string {
		out, _, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: dir})
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	keyConfig := map[string]string{"commit.gpgsign": "true", "user.signingkey": email, "user.email": email, "user.name": "Server"}

	dir := t.TempDir()
	run(dir, "init", "-b", "main")
	for key, value := range keyConfig {
		run(dir, "config", key, value)
	}
	run(dir, "commit", "--allow-empty", "-m", "first")
	first := run(dir, "rev-parse", "HEAD")
	run(dir, "commit", "--allow-empty", "-m", "second")
	fact := git.PushFact{Kind: git.PushFactRaw, Old: first, New: run(dir, "rev-parse", "HEAD")}
	readFact := func(fact git.PushFact, read func(io.Reader) error) error {
		return fact.Read(t.Context(), dir, nil, read)
	}

	require.NoError(t, verifyCommits(t.Context(), fact, dir, readFact), "the key of the repository's own config")
	require.True(t, isErrUnverifiedCommit(verifyCommits(t.Context(), fact, git.HomeDir(), readFact)), "the server has no key")

	for key, value := range keyConfig {
		run("", "config", "--global", key, value)
		defer run("", "config", "--global", "--unset", key)
	}
	require.NoError(t, verifyCommits(t.Context(), fact, git.HomeDir(), readFact), "the key of the server's config")
}
