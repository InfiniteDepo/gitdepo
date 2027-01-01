// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package markup

import (
	"context"
	"errors"
	"io"

	"forgejo.org/models/perm/access"
	"forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/user"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/markup"
	app_context "forgejo.org/services/context"
	file_service "forgejo.org/services/repository/files"
)

func ProcessorHelper() *markup.ProcessorHelper {
	return &markup.ProcessorHelper{
		ElementDir: "auto", // set dir="auto" for necessary (eg: <p>, <h?>, etc) tags
		RepoObjectsExist: func(ctx context.Context, repoID int64, ids []string) map[string]bool {
			// the repository of the text's own page: whoever may read the text sees its commit links, as before
			r, err := cache.GetWithContextCache(ctx, "render_repository", repoID, func() (*repo.Repository, error) {
				return repo.GetRepositoryByID(ctx, repoID)
			})
			if err != nil {
				return nil
			}
			return file_service.ObjectsExist(ctx, r, nil, ids)
		},
		IsUsernameMentionable: func(ctx context.Context, username string) bool {
			mentionedUser, err := user.GetUserByName(ctx, username)
			if err != nil {
				return false
			}

			giteaCtx, ok := ctx.(*app_context.Context)
			if !ok {
				// when using general context, use user's visibility to check
				return mentionedUser.Visibility.IsPublic()
			}

			// when using gitea context (web context), use user's visibility and user's permission to check
			return user.IsUserVisibleToViewer(giteaCtx, mentionedUser, giteaCtx.Doer)
		},
		GetRepoFileBlob: func(ctx context.Context, ownerName, groupName, repoName, commitSha, filePath string, language *string) (io.ReadCloser, error) {
			repo, err := repo.GetRepositoryByRef(ctx, ownerName, groupName, repoName)
			if err != nil {
				return nil, err
			}

			var user *user.User

			giteaCtx, ok := ctx.(*app_context.Context)
			if ok {
				user = giteaCtx.Doer
			}

			perms, err := access.GetUserRepoPermission(ctx, repo, user)
			if err != nil {
				return nil, err
			}
			if !perms.CanRead(unit.TypeCode) {
				return nil, errors.New("cannot access repository code")
			}

			file, err := file_service.OpenPreview(ctx, repo, nil, commitSha, filePath)
			if err != nil {
				return nil, err
			}
			if language != nil {
				*language = file.Language
			}
			content, err := file.Open()
			if err != nil {
				file.Close()
				return nil, err
			}
			return previewContent{content, file}, nil
		},
	}
}

// previewContent is the content of a file, which ends the use of the file when closed.
type previewContent struct {
	io.Reader
	file *file_service.File
}

func (c previewContent) Close() error {
	c.file.Close()
	return nil
}

// PrefetchCommitLinks asks once which words of texts, which a page of the repository r is about to render, are commits of the
// repository, so that rendering each text asks nothing (see markup.ProcessorHelper.RepoObjectsExist).
func PrefetchCommitLinks(ctx context.Context, r *repo.Repository, texts ...string) {
	var words []string
	for _, text := range texts {
		words = append(words, markup.HashWords(text)...)
	}
	if len(words) > 0 {
		file_service.ObjectsExist(ctx, r, nil, words)
	}
}
