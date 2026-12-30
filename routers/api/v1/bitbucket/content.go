// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/routers/api/v1/permissions"
	"forgejo.org/routers/api/v1/repo"
	"forgejo.org/services/context"
	notify_service "forgejo.org/services/notify"
	release_service "forgejo.org/services/release"
	repo_service "forgejo.org/services/repository"
	files_service "forgejo.org/services/repository/files"
)

// EditFile commits the multipart `content` to the file at the path on `branch` through the native files service, so
// branch protection (the default branch protection included) and the pre-receive hook apply. `sourceCommitId` is the
// commit the edit was based on (none for a new file): a file changed since then, or an existing file edited without
// it, answers 409. `sourceBranch`, if it isn't `branch`, creates `branch` from it.
func EditFile(ctx *context.APIContext) {
	r := ctx.Repo().Repository
	if r.IsMirror {
		ctx.Error(http.StatusForbidden, "", "The repository is a mirror.")
		return
	}
	// the body was limited by LimitEditBody before anything read the form
	treePath := treePathParam(ctx)
	branch, source := branchName(ctx.FormString("branch")), branchName(ctx.FormString("sourceBranch"))
	sourceCommitID := ctx.FormTrim("sourceCommitId")
	if treePath == "" || len(treePath) > maxPathLen || hasControl(treePath) {
		ctx.Error(http.StatusBadRequest, "", "A file path is required.")
		return
	}
	if branch == "" {
		ctx.Error(http.StatusBadRequest, "", "A branch is required.")
		return
	}
	if source == "" {
		source = branch
	}
	// the commit creates the branch (from sourceBranch, or the first branch of an empty repository): the checks of
	// the branch create
	if (source != branch || r.IsEmpty) && !validNewBranchName(branch) {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a valid branch name.", branch))
		return
	}
	// the native API's write check, on the branch the commit lands on
	permissions.ReqRepoBranchWriter(ctx, branch)
	if ctx.Written() {
		return
	}
	content, ok := editContent(ctx)
	if !ok {
		return
	}
	defer content.Close()

	file := &files_service.ChangeRepoFile{Operation: "create", TreePath: treePath, ContentReader: content}
	if !r.IsEmpty {
		head, ok := getBranchCommit(ctx, source)
		if !ok {
			return
		}
		atHead, ok := treeEntry(ctx, head, treePath)
		if !ok {
			return
		}
		var atSource *git.TreeEntry
		if sourceCommitID != "" {
			commit, ok := getCommit(ctx, sourceCommitID)
			if !ok {
				return
			}
			if atSource, ok = treeEntry(ctx, commit, treePath); !ok {
				return
			}
		}
		switch {
		case atHead != nil && sourceCommitID == "":
			ctx.Error(http.StatusConflict, "", fmt.Sprintf("The file '%s' already exists; send the sourceCommitId it was edited at.", treePath))
			return
		case atHead != nil && atSource == nil:
			ctx.Error(http.StatusConflict, "", fmt.Sprintf("The file '%s' has been added since commit %s.", treePath, sourceCommitID))
			return
		case atHead == nil && atSource != nil:
			ctx.Error(http.StatusConflict, "", fmt.Sprintf("The file '%s' has been deleted since commit %s.", treePath, sourceCommitID))
			return
		case atHead != nil:
			// the file as the edit saw it: the service refuses the commit if the file is no longer that blob
			file.Operation, file.SHA = "update", atSource.ID.String()
		}
	}
	message := ctx.FormString("message")
	if strings.TrimSpace(message) == "" {
		if file.Operation == "create" {
			message = ctx.Locale.TrString("repo.editor.add", treePath)
		} else {
			message = ctx.Locale.TrString("repo.editor.update", treePath)
		}
	}
	resp, err := files_service.ChangeRepoFiles(ctx, r, ctx.Doer(), &files_service.ChangeRepoFilesOptions{
		Files:     []*files_service.ChangeRepoFile{file},
		Message:   message,
		OldBranch: source,
		NewBranch: branch,
	})
	if err != nil {
		fileError(ctx, treePath, branch, err)
		return
	}
	commit, err := ctx.Repo().GitRepo.GetCommit(resp.Commit.SHA)
	if err != nil {
		serverError(ctx, "GetCommit", err)
		return
	}
	ctx.JSON(http.StatusOK, toCommit(commit))
}

// validNewBranchName applies the native branch create's name checks (GitRefName, MaxSize(100), not reserved, no
// leading "-").
func validNewBranchName(name string) bool {
	return git.IsValidRefPattern(name) && len(name) <= 100 && !git.IsReservedRefName(name) && !strings.HasPrefix(name, "-")
}

// treeEntry is the entry of the path at the commit, nil if there is none; on false it has answered.
func treeEntry(ctx *context.APIContext, commit *git.Commit, treePath string) (*git.TreeEntry, bool) {
	entry, err := commit.GetTreeEntryByPath(treePath)
	if git.IsErrNotExist(err) {
		return nil, true
	} else if err != nil {
		serverError(ctx, "GetTreeEntryByPath", err)
		return nil, false
	}
	return entry, true
}

// LimitEditBody caps the body of a file edit at [repository.upload] FILE_MAX_SIZE plus 1 MiB for the other fields. It
// runs before any middleware reads the form, so a larger body is refused (413) without being read in full.
func LimitEditBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/browse/") {
			req.Body = http.MaxBytesReader(w, req.Body, setting.Repository.Upload.FileMaxSize<<20+1<<20)
		}
		next.ServeHTTP(w, req)
	})
}

// editContent opens the multipart `content` (a file or a plain field), at most [repository.upload] FILE_MAX_SIZE.
func editContent(ctx *context.APIContext) (multipart.File, bool) {
	maxSize := setting.Repository.Upload.FileMaxSize << 20
	f, header, err := ctx.Req.FormFile("content")
	switch {
	case err == nil:
		if header.Size > maxSize {
			f.Close()
			ctx.Error(http.StatusRequestEntityTooLarge, "", fmt.Sprintf("The content is larger than %d MB.", setting.Repository.Upload.FileMaxSize))
			return nil, false
		}
		return f, true
	case errors.Is(err, http.ErrMissingFile):
		if ctx.Req.MultipartForm == nil {
			ctx.Error(http.StatusBadRequest, "", "The request must be multipart/form-data.")
			return nil, false
		}
		values, ok := ctx.Req.MultipartForm.Value["content"]
		if !ok {
			ctx.Error(http.StatusBadRequest, "", "The content is required.")
			return nil, false
		}
		if int64(len(values[0])) > maxSize {
			ctx.Error(http.StatusRequestEntityTooLarge, "", fmt.Sprintf("The content is larger than %d MB.", setting.Repository.Upload.FileMaxSize))
			return nil, false
		}
		return nopFile{strings.NewReader(values[0])}, true
	case errors.Is(err, http.ErrNotMultipart):
		ctx.Error(http.StatusBadRequest, "", "The request must be multipart/form-data.")
	default:
		ctx.Error(http.StatusBadRequest, "", "The multipart request could not be read.")
	}
	return nil, false
}

type nopFile struct{ *strings.Reader }

func (nopFile) Close() error { return nil }

// getBranchCommit is the head commit of a branch, 404 NoSuchBranchException if there is none.
func getBranchCommit(ctx *context.APIContext, branch string) (*git.Commit, bool) {
	var commit *git.Commit
	var err error = git.ErrNotExist{ID: branch}
	if !hasControl(branch) && git.IsValidRefPattern(branch) {
		commit, err = ctx.Repo().GitRepo.GetBranchCommit(branch)
	}
	if git.IsErrNotExist(err) {
		writeNotFound(ctx, exNoSuchBranch, fmt.Sprintf("Branch '%s' does not exist in repository '%s'.", branch, ctx.Repo().Repository.LowerName))
		return nil, false
	} else if err != nil {
		serverError(ctx, "GetBranchCommit", err)
		return nil, false
	}
	return commit, true
}

// fileError answers an error of the files service as the native API does, in Bitbucket's statuses.
func fileError(ctx *context.APIContext, treePath, branch string, err error) {
	switch {
	case models.IsErrUserCannotCommit(err), models.IsErrFilePathProtected(err):
		ctx.Error(http.StatusForbidden, "", fmt.Sprintf("You can't commit to branch '%s'.", branch))
	case git.IsErrPushRejected(err):
		if message := repo.ProtectedBranchRefusal(err); message != "" {
			ctx.Error(http.StatusForbidden, "", message)
		} else {
			ctx.Error(http.StatusForbidden, "", fmt.Sprintf("The commit to branch '%s' was rejected.", branch))
		}
	case models.IsErrCommitIDDoesNotMatch(err), models.IsErrSHADoesNotMatch(err), models.IsErrRepoFileAlreadyExists(err),
		git_model.IsErrBranchAlreadyExists(err), git.IsErrPushOutOfDate(err):
		ctx.Error(http.StatusConflict, "", fmt.Sprintf("The file '%s' or branch '%s' has changed since the edit was started.", treePath, branch))
	case models.IsErrFilenameInvalid(err), models.IsErrFilePathInvalid(err):
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a valid file path.", treePath))
	case git_model.IsErrBranchNotExist(err), git.IsErrBranchNotExist(err):
		writeNotFound(ctx, exNoSuchBranch, fmt.Sprintf("Branch '%s' does not exist in repository '%s'.", branch, ctx.Repo().Repository.LowerName))
	default:
		serverError(ctx, "ChangeRepoFiles", err)
	}
}

// SetDefaultBranch sets the default branch (`id`, refs/heads/<name> or the name) through the service the native API
// uses; 204. In an empty repository only the name is stored.
func SetDefaultBranch(ctx *context.APIContext) {
	var req struct {
		ID string `json:"id"`
	}
	if !readJSON(ctx, &req) {
		return
	}
	name := branchName(req.ID)
	if name == "" || len(name) > 255 || !git.IsValidRefPattern(name) {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a valid branch name.", req.ID))
		return
	}
	r := ctx.Repo().Repository
	switch {
	case r.DefaultBranch == name:
	case r.IsEmpty:
		r.DefaultBranch = name
		if err := repo_service.UpdateRepository(ctx, r, false); err != nil {
			serverError(ctx, "UpdateRepository", err)
			return
		}
		notify_service.ChangeDefaultBranch(ctx, r)
	default:
		err := repo_service.SetRepoDefaultBranch(ctx, r, ctx.Repo().GitRepo, name)
		if git_model.IsErrBranchNotExist(err) {
			writeNotFound(ctx, exNoSuchBranch, fmt.Sprintf("Branch '%s' does not exist in repository '%s'.", name, r.LowerName))
			return
		} else if err != nil {
			serverError(ctx, "SetRepoDefaultBranch", err)
			return
		}
	}
	ctx.Status(http.StatusNoContent)
}

// CreateTag creates a tag (`name`, `startPoint`: a commit ID or ref, the default branch if left out; `message` makes
// it annotated) through the native release service, so protected tags apply.
func CreateTag(ctx *context.APIContext) {
	if !writableGitRepo(ctx) {
		return
	}
	var req struct {
		Name       string `json:"name"`
		StartPoint string `json:"startPoint"`
		Message    string `json:"message"`
	}
	if !readJSON(ctx, &req) {
		return
	}
	name := strings.TrimPrefix(strings.TrimSpace(req.Name), git.TagPrefix)
	if name == "" || hasControl(name) || !git.IsValidRefPattern(name) {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a valid tag name.", req.Name))
		return
	}
	start := req.StartPoint
	if start == "" {
		start = ctx.Repo().Repository.DefaultBranch
	}
	commit, ok := getCommit(ctx, start)
	if !ok {
		return
	}
	err := release_service.CreateNewTag(ctx, ctx.Doer(), ctx.Repo().Repository, commit.ID.String(), name, req.Message)
	switch {
	case err == nil:
	case models.IsErrTagAlreadyExists(err):
		ctx.Error(http.StatusConflict, "", fmt.Sprintf("Tag '%s' already exists in this repository.", name))
		return
	case models.IsErrProtectedTagName(err):
		ctx.Error(http.StatusForbidden, "", fmt.Sprintf("Tag '%s' is protected and can't be created by you.", name))
		return
	case models.IsErrInvalidTagName(err):
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a valid tag name.", name))
		return
	case models.IsErrInvalidTagTarget(err):
		ctx.Error(http.StatusBadRequest, "", "The start point must be a branch, a tag or a commit of one.")
		return
	default:
		serverError(ctx, "CreateNewTag", err)
		return
	}
	refs, err := tagRefs(ctx, false, name, 0)
	if err != nil || len(refs) == 0 {
		serverError(ctx, "tagRefs", err)
		return
	}
	ctx.JSON(http.StatusOK, refs[0])
}

// DeleteTag deletes a tag through the native release service, so protected tags apply; a tag of a release answers
// 409, as in the native API.
func DeleteTag(ctx *context.APIContext) {
	name := ctx.Params("*")
	r := ctx.Repo().Repository
	rel, err := repo_model.GetRelease(ctx, r.ID, name)
	if repo_model.IsErrReleaseNotExist(err) {
		writeNotFound(ctx, exNoSuchTag, fmt.Sprintf("Tag %s does not exist in this repository.", name))
		return
	} else if err != nil {
		serverError(ctx, "GetRelease", err)
		return
	}
	if !rel.IsTag {
		ctx.Error(http.StatusConflict, "", fmt.Sprintf("Tag '%s' belongs to a release; delete the release instead.", name))
		return
	}
	if err := release_service.DeleteReleaseByID(ctx, r, rel, ctx.Doer(), true); models.IsErrProtectedTagName(err) {
		ctx.Error(http.StatusForbidden, "", fmt.Sprintf("Tag '%s' is protected and can't be deleted by you.", name))
		return
	} else if err != nil {
		serverError(ctx, "DeleteReleaseByID", err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
