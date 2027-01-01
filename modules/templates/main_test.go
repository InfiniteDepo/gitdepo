// Copyright 2024 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package templates_test

import (
	"context"
	"testing"

	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/markup"
)

func TestMain(m *testing.M) {
	markup.Init(&markup.ProcessorHelper{
		IsUsernameMentionable: func(ctx context.Context, username string) bool {
			return username == "mention-user"
		},
		RepoObjectsExist: objectsExist,
	})
	unittest.MainTest(m)
}

// objectsExist is markup.ProcessorHelper.RepoObjectsExist for the tests: the repository of the metas is user13/repo11.
func objectsExist(ctx context.Context, repoID int64, ids []string) map[string]bool {
	gitRepo, err := git.OpenRepository(ctx, "../../tests/gitea-repositories-meta/user13/repo11.git/")
	if err != nil {
		return nil
	}
	defer gitRepo.Close()
	exist := map[string]bool{}
	for _, id := range ids {
		if gitRepo.IsReferenceExist(id) {
			exist[id] = true
		}
	}
	return exist
}
