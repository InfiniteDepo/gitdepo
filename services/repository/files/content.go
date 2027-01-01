// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package files

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"strings"

	"forgejo.org/models"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
)

// ContentType repo content type
type ContentType string

// The string representations of different content types
const (
	// ContentTypeRegular regular content type (file)
	ContentTypeRegular ContentType = "file"
	// ContentTypeDir dir content type (dir)
	ContentTypeDir ContentType = "dir"
	// ContentLink link content type (symlink)
	ContentTypeLink ContentType = "symlink"
	// ContentTag submodule content type (submodule)
	ContentTypeSubmodule ContentType = "submodule"
)

// String gets the string of ContentType
func (ct *ContentType) String() string {
	return string(*ct)
}

// GetContentsOrList gets the meta data of a file's contents (*ContentsResponse) if treePath not a tree
// directory, otherwise a listing of file contents ([]*ContentsResponse). Ref can be a branch, commit or tag
func GetContentsOrList(ctx context.Context, repo *repo_model.Repository, treePath, ref string) (any, error) {
	if repo.IsEmpty {
		return make([]any, 0), nil
	}
	c, err := openContents(ctx, repo, treePath, ref, true)
	if err != nil {
		return nil, err
	}
	if c.view.Kind != git.ViewTree {
		return c.response(c.view.Self, c.treePath, true)
	}

	// We are in a directory, so we return a list of FileContentResponse objects, in git's order: by name, a
	// directory as if its name ended in a slash
	entries := slices.Clone(c.view.Entries)
	gitName := func(e *git.ViewEntry) string {
		if e.IsDir() {
			return e.Name + "/"
		}
		return e.Name
	}
	slices.SortFunc(entries, func(a, b *git.ViewEntry) int { return strings.Compare(gitName(a), gitName(b)) })
	var fileList []*api.ContentsResponse
	for _, e := range entries {
		fileContentResponse, err := c.response(e, path.Join(c.treePath, e.Name), false)
		if err != nil {
			return nil, err
		}
		fileList = append(fileList, fileContentResponse)
	}
	return fileList, nil
}

// GetContents gets the meta data on a file's contents. Ref can be a branch, commit or tag
func GetContents(ctx context.Context, repo *repo_model.Repository, treePath, ref string, forList bool) (*api.ContentsResponse, error) {
	c, err := openContents(ctx, repo, treePath, ref, !forList)
	if err != nil {
		return nil, err
	}
	return c.response(c.view.Self, c.treePath, !forList)
}

// contents is the detailed view of a path in a ref, with what the links of its responses are made of.
type contents struct {
	repo     *repo_model.Repository
	view     *git.View
	content  string // of the view's file, in base64: "" for one that is too large or wasn't asked for
	treePath string
	origRef  string
	ref      string
	refType  git.ObjectType
}

// openContents reads the detailed view of treePath in ref, and the content of a file when withContent, for a
// repository on a routed share with one operation in its Git pod. The caller has checked permissions.
func openContents(ctx context.Context, repo *repo_model.Repository, treePath, ref string, withContent bool) (*contents, error) {
	if ref == "" {
		ref = repo.DefaultBranch
	}
	c := &contents{repo: repo, origRef: ref}

	// Check that the path given in opts.treePath is valid (not a git path)
	c.treePath = CleanUploadFileName(treePath)
	if c.treePath == "" && treePath != "" {
		return nil, models.ErrFilenameInvalid{
			Path: treePath,
		}
	}

	gitRepo, closer, err := gitrepo.RepositoryFromContextOrOpen(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer closer.Close()

	// Get the commit object for the ref
	commit, err := gitRepo.GetCommit(ref)
	if err != nil {
		return nil, err
	}
	commitID := commit.ID.String()
	if len(ref) >= 4 && strings.HasPrefix(commitID, ref) {
		ref = commitID
	}
	c.ref = ref
	if c.refType = gitRepo.GetRefType(ref); c.refType == "invalid" {
		return nil, fmt.Errorf("no commit found for the ref [ref: %s]", ref)
	}
	if err := gitRepo.AddLastCommitCache(repo.GetCommitsCountCacheKey(ref, c.refType != git.ObjectCommit), repo.FullName(), commitID); err != nil {
		return nil, err
	}
	view, err := openDetailedView(ctx, repo, gitRepo, commitID, c.treePath)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	c.view = view.View
	if self := view.Self; withContent && view.Kind == git.ViewFile && !self.IsLink() && self.Size <= setting.API.DefaultMaxBlobSize {
		body, err := view.Content()
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		c.content = base64.StdEncoding.EncodeToString(content)
	}
	return c, nil
}

// response returns what the API shows of an entry of the view at treePath, with the content of the view's file when
// withContent.
func (c *contents) response(e *git.ViewEntry, treePath string, withContent bool) (*api.ContentsResponse, error) {
	lastCommit := c.view.Commit(e.Commit)
	if lastCommit == nil {
		return nil, fmt.Errorf("no last commit found for %s", treePath)
	}
	selfURLString := c.repo.APIURL() + "/contents/" + util.PathEscapeSegments(treePath) + "?ref=" + url.QueryEscape(c.origRef)

	// All content types have these fields in populated
	contentsResponse := &api.ContentsResponse{
		Name:           e.Name,
		Path:           treePath,
		SHA:            e.ID,
		LastCommitSHA:  e.Commit,
		LastCommitWhen: lastCommit.Committer.When,
		Size:           e.Size,
		URL:            &selfURLString,
		Links: &api.FileLinksResponse{
			Self: &selfURLString,
		},
	}

	// Now populate the rest of the ContentsResponse based on entry type
	switch {
	case e.IsDir():
		contentsResponse.Type = string(ContentTypeDir)
	case e.IsLink():
		contentsResponse.Type = string(ContentTypeLink)
		// The target of a symlink file is the content of the file
		contentsResponse.Target = &e.Target
	case e.IsSubmodule():
		contentsResponse.Type = string(ContentTypeSubmodule)
		if e.URL != "" {
			contentsResponse.SubmoduleGitURL = &e.URL
		}
	default:
		contentsResponse.Type = string(ContentTypeRegular)
		// We don't show the content if we are getting a list of FileContentResponses
		if withContent {
			encoding := "base64"
			contentsResponse.Encoding, contentsResponse.Content = &encoding, &c.content
		}
	}
	// Handle links
	if !e.IsDir() && !e.IsSubmodule() {
		downloadURLString := c.repo.HTMLURL() + "/raw/" + url.PathEscape(string(c.refType)) + "/" + util.PathEscapeSegments(c.ref) + "/" + util.PathEscapeSegments(treePath)
		contentsResponse.DownloadURL = &downloadURLString
	}
	if !e.IsSubmodule() {
		htmlURLString := c.repo.HTMLURL() + "/src/" + url.PathEscape(string(c.refType)) + "/" + util.PathEscapeSegments(c.ref) + "/" + util.PathEscapeSegments(treePath)
		contentsResponse.HTMLURL = &htmlURLString
		contentsResponse.Links.HTMLURL = &htmlURLString

		gitURLString := c.repo.APIURL() + "/git/blobs/" + url.PathEscape(e.ID)
		contentsResponse.GitURL = &gitURLString
		contentsResponse.Links.GitURL = &gitURLString
	}

	return contentsResponse, nil
}

// GetBlobsBySHA gets multiple GitBlobs of a repository by sha hash.
func GetBlobsBySHA(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, shas []string) ([]*api.GitBlob, error) {
	if len(shas) > setting.API.MaxResponseItems {
		shas = shas[:setting.API.MaxResponseItems]
	}

	blobs := make([]*api.GitBlob, 0, len(shas))
	for _, sha := range shas {
		blob, err := GetBlobBySHA(ctx, repo, gitRepo, sha)
		if err != nil {
			return nil, err
		}
		blobs = append(blobs, blob)
	}
	return blobs, nil
}

// GetBlobBySHA get the GitBlob of a repository using a sha hash. The caller has checked permissions. For a
// repository on a routed share its Git pod reads the blob with one operation.
func GetBlobBySHA(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, sha string) (*api.GitBlob, error) {
	return readOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpBlob, Commit: sha, Detail: true}, func(r io.Reader) (*api.GitBlob, error) {
		blob := &api.GitBlob{Encoding: "base64"}
		if _, err := fmt.Fscanf(r, "%s %d\n", &blob.SHA, &blob.Size); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		blob.URL = repo.APIURL() + "/git/blobs/" + url.PathEscape(blob.SHA)
		if blob.Size <= setting.API.DefaultMaxBlobSize {
			content, err := io.ReadAll(r)
			if err != nil {
				return nil, err
			}
			if int64(len(content)) != blob.Size {
				return nil, io.ErrUnexpectedEOF
			}
			blob.Content = base64.StdEncoding.EncodeToString(content)
		}
		return blob, nil
	})
}

// TryGetContentLanguage tries to get the (linguist) language of the file content
func TryGetContentLanguage(gitRepo *git.Repository, commitID, treePath string) (string, error) {
	attribute, err := gitRepo.GitAttributeFirst(commitID, treePath, "linguist-language", "gitlab-language")
	return attribute.Prefix(), err
}
