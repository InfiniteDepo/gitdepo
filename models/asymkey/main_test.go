// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package asymkey

import (
	"testing"

	"forgejo.org/models/unittest"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m, &unittest.TestOptions{
		FixtureFiles: []string{
			"gpg_key.yml",
			"public_key.yml",
			"TestParseCommitWithSSHSignature/public_key.yml",
			"user.yml",
			"email_address.yml",
			"repository.yml",
			"x509_trust_anchor.yml",
			"org_deploy_key.yml",
			"org_deploy_key_repo.yml",
		},
	})
}
