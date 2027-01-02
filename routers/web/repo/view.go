// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2017 The Gitea Authors. All rights reserved.
// Copyright 2023 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bytes"
	gocontext "context"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"image"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	_ "image/gif"  // for processing gif images
	_ "image/jpeg" // for processing jpeg images
	_ "image/png"  // for processing png images

	activities_model "forgejo.org/models/activities"
	admin_model "forgejo.org/models/admin"
	asymkey_model "forgejo.org/models/asymkey"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	unit_model "forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/actions"
	"forgejo.org/modules/base"
	"forgejo.org/modules/charset"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/highlight"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/lfs"
	"forgejo.org/modules/log"
	"forgejo.org/modules/markup"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/svg"
	"forgejo.org/modules/translation"
	"forgejo.org/modules/typesniffer"
	"forgejo.org/modules/util"
	"forgejo.org/routers/web/feed"
	"forgejo.org/services/context"
	funding_service "forgejo.org/services/funding"
	issue_service "forgejo.org/services/issue"
	pull_service "forgejo.org/services/pull"
	repo_service "forgejo.org/services/repository"
	files_service "forgejo.org/services/repository/files"

	"github.com/editorconfig/editorconfig-core-go/v2"

	_ "golang.org/x/image/bmp"  // for processing bmp images
	_ "golang.org/x/image/webp" // for processing webp images
)

const (
	tplRepoEMPTY    base.TplName = "repo/empty"
	tplRepoHome     base.TplName = "repo/home"
	tplRepoViewList base.TplName = "repo/view_list"
	tplWatchers     base.TplName = "repo/watchers"
	tplForks        base.TplName = "repo/forks"
	tplMigrating    base.TplName = "repo/migrate/migrating"
)

func renderDirectory(ctx *context.Context, view *files_service.View) {
	renderDirectoryFiles(ctx, view)
	if ctx.Written() {
		return
	}

	if ctx.Repo.TreePath != "" {
		ctx.Data["HideRepoInfo"] = true
		ctx.Data["Title"] = ctx.Tr("repo.file.title", ctx.Repo.Repository.Name+"/"+ctx.Repo.TreePath, ctx.Repo.RefName)
	}

	renderReadmeFile(ctx, view)
}

type fileInfo struct {
	isTextFile bool
	isLFSFile  bool
	fileSize   int64
	lfsMeta    *lfs.Pointer
	st         typesniffer.SniffedType
}

// sniffFile reads the start of a file to find what it is; an LFS pointer is replaced by its object. It returns what
// it read and the reader of the rest, which the caller closes.
func sniffFile(ctx gocontext.Context, repoID int64, dataRc io.ReadCloser, name string, size int64) ([]byte, io.ReadCloser, *fileInfo, error) {
	buf := make([]byte, 1024)
	n, _ := util.ReadAtMost(dataRc, buf)
	buf = buf[:n]

	// FIXME: For the /render/ endpoint and other places, if the LFS server is
	// disabled, we should declare the content type to be merely text (as we'd be
	// showing the pointer), otherwise the rendering is different depending on
	// e.g. whether the LFS pointer file has the file extension of an image or a
	// Markdown file.
	st := typesniffer.DetectContentType(buf, name)
	isTextFile := st.IsText()

	// FIXME: what happens when README file is an image?
	if !isTextFile || !setting.LFS.StartServer {
		return buf, dataRc, &fileInfo{isTextFile, false, size, nil, st}, nil
	}

	pointer, _ := lfs.ReadPointerFromBuffer(buf)
	if !pointer.IsValid() { // fallback to plain file
		return buf, dataRc, &fileInfo{isTextFile, false, size, nil, st}, nil
	}

	meta, err := git_model.GetLFSMetaObjectByOid(ctx, repoID, pointer.Oid)
	if err != nil { // fallback to plain file
		log.Warn("Unable to access LFS pointer %s in repo %d: %v", pointer.Oid, repoID, err)
		return buf, dataRc, &fileInfo{isTextFile, false, size, nil, st}, nil
	}

	dataRc.Close()

	dataRc, err = lfs.ReadMetaObject(pointer)
	if err != nil {
		return nil, nil, nil, err
	}

	buf = make([]byte, 1024)
	n, err = util.ReadAtMost(dataRc, buf)
	if err != nil {
		dataRc.Close()
		return nil, nil, nil, err
	}
	buf = buf[:n]

	st = typesniffer.DetectContentType(buf, name)

	return buf, dataRc, &fileInfo{st.IsText(), true, meta.Size, &meta.Pointer, st}, nil
}

func renderReadmeFile(ctx *context.Context, view *files_service.View) {
	readmeFile := view.Readme
	if readmeFile == nil { // none, or only a broken symbolic link
		return
	}
	subfolder := readmeFile.Dir

	ctx.Data["RawFileLink"] = ""
	ctx.Data["ReadmeInList"] = true
	ctx.Data["ReadmeExist"] = true
	ctx.Data["FileIsSymlink"] = readmeFile.Link

	content, err := view.Content()
	if err != nil {
		ctx.ServerError("Content", err)
		return
	}
	// the view closes its content; sniffFile closes what it is given when it puts an LFS object in its place
	buf, dataRc, fInfo, err := sniffFile(ctx, ctx.Repo.Repository.ID, io.NopCloser(content), readmeFile.Target, readmeFile.Size)
	if err != nil {
		ctx.ServerError("getFileReader", err)
		return
	}
	defer dataRc.Close()

	ctx.Data["FileIsText"] = fInfo.isTextFile
	ctx.Data["FileName"] = path.Join(subfolder, readmeFile.Name)
	ctx.Data["IsLFSFile"] = fInfo.isLFSFile

	if fInfo.isLFSFile {
		filenameBase64 := base64.RawURLEncoding.EncodeToString([]byte(readmeFile.Name))
		ctx.Data["RawFileLink"] = fmt.Sprintf("%s.git/info/lfs/objects/%s/%s", ctx.Repo.Repository.Link(), url.PathEscape(fInfo.lfsMeta.Oid), url.PathEscape(filenameBase64))
	}

	if !fInfo.isTextFile {
		return
	}

	if fInfo.fileSize >= setting.UI.MaxDisplayFileSize {
		// Pretend that this is a normal text file to display 'This file is too large to be shown'
		ctx.Data["IsFileTooLarge"] = true
		ctx.Data["IsTextFile"] = true
		ctx.Data["FileSize"] = fInfo.fileSize
		return
	}

	rd := charset.ToUTF8WithFallbackReader(io.MultiReader(bytes.NewReader(buf), dataRc), charset.ConvertOpts{})

	if markupType := markup.Type(readmeFile.Name); markupType != "" {
		ctx.Data["IsMarkup"] = true
		ctx.Data["MarkupType"] = markupType

		ctx.Data["EscapeStatus"], ctx.Data["FileContent"], err = markupRender(ctx, &markup.RenderContext{
			Ctx:          ctx,
			RelativePath: path.Join(ctx.Repo.TreePath, readmeFile.Name), // ctx.Repo.TreePath is the directory not the Readme so we must append the Readme filename (and path).
			Links: markup.Links{
				Base:       ctx.Repo.RepoLink,
				BranchPath: ctx.Repo.BranchNameSubURL(),
				TreePath:   path.Join(ctx.Repo.TreePath, subfolder),
			},
			Metas:   ctx.Repo.Repository.ComposeDocumentMetas(ctx),
			GitRepo: ctx.Repo.GitRepo,
		}, rd)
		if err != nil {
			log.Error("Render failed for %s in %-v: %v Falling back to rendering source", readmeFile.Name, ctx.Repo.Repository, err)
			delete(ctx.Data, "IsMarkup")
		}
	}

	if ctx.Data["IsMarkup"] != true {
		ctx.Data["IsPlainText"] = true
		content, err := io.ReadAll(rd)
		if err != nil {
			log.Error("Read readme content failed: %v", err)
		}
		contentEscaped := template.HTMLEscapeString(util.UnsafeBytesToString(content))
		ctx.Data["EscapeStatus"], ctx.Data["FileContent"] = charset.EscapeControlHTML(template.HTML(contentEscaped), ctx.Locale, charset.FileviewContext)
	}

	if !fInfo.isLFSFile && ctx.Repo.CanEnableEditor(ctx, ctx.Doer) && !ctx.Repo.WritesLocked() {
		ctx.Data["CanEditReadmeFile"] = true
	}
}

func loadLatestCommitData(ctx *context.Context, latestCommit *git.Commit) bool {
	// Show latest commit info of repository in table header,
	// or of directory if not in root directory.
	ctx.Data["LatestCommit"] = latestCommit
	if latestCommit != nil {
		verification := asymkey_model.ParseCommitWithSignature(ctx, latestCommit)

		if err := asymkey_model.CalculateTrustStatus(verification, ctx.Repo.Repository.GetTrustModel(), func(user *user_model.User) (bool, error) {
			return repo_model.IsOwnerMemberCollaborator(ctx, ctx.Repo.Repository, user.ID)
		}, nil); err != nil {
			ctx.ServerError("CalculateTrustStatus", err)
			return false
		}
		ctx.Data["LatestCommitVerification"] = verification
		ctx.Data["LatestCommitUser"] = user_model.ValidateCommitWithEmail(ctx, latestCommit)

		statuses, _, err := git_model.GetLatestCommitStatus(ctx, ctx.Repo.Repository.ID, latestCommit.ID.String(), db.ListOptionsAll)
		if err != nil {
			log.Error("GetLatestCommitStatus: %v", err)
		}

		ctx.Data["LatestCommitStatus"] = git_model.CalcCommitStatus(statuses)
		ctx.Data["LatestCommitStatuses"] = statuses
	}

	return true
}

// checkedFile reports whether the page of the file at treePath also shows what is wrong in it, which needs all of it.
func checkedFile(treePath string) bool {
	return treePath == ".editorconfig" || issue_service.IsTemplateConfig(treePath) || actions.IsWorkflow(treePath) ||
		slices.Contains(codeOwnersPaths, treePath) || funding_service.CouldBeFundingConfig(treePath)
}

var codeOwnersPaths = []string{"CODEOWNERS", "docs/CODEOWNERS", ".gitea/CODEOWNERS", ".forgejo/CODEOWNERS"}

func renderFile(ctx *context.Context, view *files_service.View) {
	ctx.Data["IsViewFile"] = true
	ctx.Data["HideRepoInfo"] = true
	file := view.File
	name := path.Base(ctx.Repo.TreePath)
	body, err := view.Content()
	if err != nil {
		ctx.ServerError("Content", err)
		return
	}
	// what the checks of the file's own content read: the file as git has it (of an LFS file its pointer)
	var checked []byte
	if checkedFile(ctx.Repo.TreePath) {
		if checked, err = io.ReadAll(io.LimitReader(body, setting.UI.MaxDisplayFileSize)); err != nil {
			ctx.ServerError("ReadAll", err)
			return
		}
		body = io.NopCloser(io.MultiReader(bytes.NewReader(checked), body))
	} else {
		body = io.NopCloser(body) // the view closes its content; sniffFile closes what it is given
	}
	buf, dataRc, fInfo, err := sniffFile(ctx, ctx.Repo.Repository.ID, body, name, file.Size)
	if err != nil {
		ctx.ServerError("getFileReader", err)
		return
	}
	defer dataRc.Close()

	ctx.Data["Title"] = ctx.Tr("repo.file.title", ctx.Repo.Repository.Name+"/"+ctx.Repo.TreePath, ctx.Repo.RefName)
	ctx.Data["FileIsSymlink"] = file.IsLink()
	ctx.Data["FileName"] = name
	ctx.Data["RawFileLink"] = ctx.Repo.RepoLink + "/raw/" + ctx.Repo.BranchNameSubURL() + "/" + util.PathEscapeSegments(ctx.Repo.TreePath)

	ctx.Data["OpenGraphTitle"] = ctx.Data["Title"]
	ctx.Data["OpenGraphURL"] = ctx.Data["CanonicalURL"]
	ctx.Data["OpenGraphNoDescription"] = true

	if file.Target != "" {
		ctx.Data["SymlinkURL"] = ctx.Repo.RepoLink + "/src/" + ctx.Repo.BranchNameSubURL() + "/" + util.PathEscapeSegments(file.Target)
	}

	if !loadLatestCommitData(ctx, view.Commit(view.Latest)) {
		return
	}

	// checks that read all of a file would report of a part of it what isn't in the file
	whole := file.Size <= setting.UI.MaxDisplayFileSize
	if ctx.Repo.TreePath == ".editorconfig" {
		editorconfigErr := error(git.ErrNotExist{RelPath: ".editorconfig"})
		if file.Size < setting.UI.MaxDisplayFileSize {
			var editorconfigWarning error
			_, editorconfigWarning, editorconfigErr = editorconfig.ParseGraceful(bytes.NewReader(checked))
			if editorconfigWarning != nil {
				ctx.Data["FileWarning"] = strings.TrimSpace(editorconfigWarning.Error())
			}
		}
		if editorconfigErr != nil {
			ctx.Data["FileError"] = strings.TrimSpace(editorconfigErr.Error())
		}
	} else if whole && issue_service.IsTemplateConfig(ctx.Repo.TreePath) {
		_, issueConfigErr := issue_service.ParseTemplateConfig(checked)
		if issueConfigErr != nil {
			ctx.Data["FileError"] = strings.TrimSpace(issueConfigErr.Error())
		}
	} else if whole && actions.IsWorkflow(ctx.Repo.TreePath) {
		_, workFlowErr := actions.ReadWorkflowStrict(checked)
		if workFlowErr != nil {
			ctx.Data["FileError"] = ctx.Locale.Tr("actions.runs.invalid_workflow_helper", workFlowErr.Error())
		}
	} else if slices.Contains(codeOwnersPaths, ctx.Repo.TreePath) {
		owners := issues_model.ParseCodeOwners(ctx, ctx.Repo.Repository.OwnerID, io.NopCloser(bytes.NewReader(checked)), file.Size > setting.UI.MaxDisplayFileSize)
		if len(owners.Warnings) > 0 {
			ctx.Data["FileWarning"] = strings.Join(owners.Warnings, "\n")
		}
		// owners who can't approve, with the reasons the viewer may see, only to those who can change the file: to
		// anyone else the mark would tell whether an account can sign in
		if ctx.Repo.CanWrite(unit_model.TypeCode) {
			viewer := pull_service.NewOwnerViewer(ctx, ctx.Doer, ctx.Repo.Repository, ctx.Repo.IsAdmin())
			if marks, more, err := pull_service.CodeOwnerLineMarks(ctx, ctx.Repo.Repository, viewer, owners.Rules); err != nil {
				log.Error("CodeOwnerLineMarks: %v", err)
			} else {
				ctx.Data["CodeOwnerMarks"], ctx.Data["CodeOwnerMarksMore"] = marks, more
			}
		}
	} else if ctx.Repo.TreePath == ".gitmodules" {
		if fInfo.fileSize > git.MaxGitmodulesFileSize {
			ctx.Data["FileWarning"] = ctx.Locale.Tr("repo.view.gitmodules_too_large")
		}
	} else if whole && funding_service.CouldBeFundingConfig(ctx.Repo.TreePath) {
		if errs := funding_service.ConfigErrors(checked); len(errs) > 0 {
			ctx.Data["FileError"], ctx.Data["FileErrorDetails"] = renderFundingErrors(ctx.Locale, errs)
		}
	}

	isDisplayingSource := ctx.FormString("display") == "source"
	isDisplayingRendered := !isDisplayingSource

	if fInfo.isLFSFile {
		ctx.Data["RawFileLink"] = ctx.Repo.RepoLink + "/media/" + ctx.Repo.BranchNameSubURL() + "/" + util.PathEscapeSegments(ctx.Repo.TreePath)
	}

	isRepresentableAsText := fInfo.st.IsRepresentableAsText()
	if !isRepresentableAsText {
		// If we can't show plain text, always try to render.
		isDisplayingSource = false
		isDisplayingRendered = true
	}
	ctx.Data["IsLFSFile"] = fInfo.isLFSFile
	ctx.Data["FileSize"] = fInfo.fileSize
	ctx.Data["IsTextFile"] = fInfo.isTextFile
	ctx.Data["IsRepresentableAsText"] = isRepresentableAsText
	ctx.Data["IsDisplayingSource"] = isDisplayingSource
	ctx.Data["IsDisplayingRendered"] = isDisplayingRendered
	ctx.Data["IsExecutable"] = file.IsExecutable()

	isTextSource := fInfo.isTextFile || isDisplayingSource
	ctx.Data["IsTextSource"] = isTextSource
	if isTextSource {
		ctx.Data["CanCopyContent"] = true
	}

	// Check LFS Lock
	lfsLock, err := git_model.GetTreePathLock(ctx, ctx.Repo.Repository.ID, ctx.Repo.TreePath)
	ctx.Data["LFSLock"] = lfsLock
	if err != nil {
		ctx.ServerError("GetTreePathLock", err)
		return
	}
	if lfsLock != nil {
		u, err := user_model.GetUserByID(ctx, lfsLock.OwnerID)
		if err != nil {
			ctx.ServerError("GetTreePathLock", err)
			return
		}
		ctx.Data["LFSLockOwner"] = u.Name
		ctx.Data["LFSLockOwnerHomeLink"] = u.HomeLink()
		ctx.Data["LFSLockHint"] = ctx.Tr("repo.editor.this_file_locked")
	}

	// Assume file is not editable first.
	if fInfo.isLFSFile {
		ctx.Data["EditFileTooltip"] = ctx.Tr("repo.editor.cannot_edit_lfs_files")
	} else if !isRepresentableAsText {
		ctx.Data["EditFileTooltip"] = ctx.Tr("repo.editor.cannot_edit_non_text_files")
	}

	switch {
	case isRepresentableAsText:
		if fInfo.st.IsSvgImage() {
			ctx.Data["IsImageFile"] = true
			ctx.Data["CanCopyContent"] = true
			ctx.Data["HasSourceRenderedToggle"] = true
		}

		if fInfo.fileSize >= setting.UI.MaxDisplayFileSize {
			ctx.Data["IsFileTooLarge"] = true
			break
		}

		rd := charset.ToUTF8WithFallbackReader(io.MultiReader(bytes.NewReader(buf), dataRc), charset.ConvertOpts{})

		shouldRenderSource := ctx.FormString("display") == "source"
		readmeExist := util.IsReadmeFileName(name)
		ctx.Data["ReadmeExist"] = readmeExist

		markupType := markup.Type(name)
		// If the markup is detected by custom markup renderer it should not be reset later on
		// to not pass it down to the render context.
		detected := false
		if markupType == "" {
			detected = true
			markupType = markup.DetectRendererType(name, bytes.NewReader(buf))
		}
		if markupType != "" {
			ctx.Data["HasSourceRenderedToggle"] = true
		}

		if markupType != "" && !shouldRenderSource {
			ctx.Data["IsMarkup"] = true
			ctx.Data["MarkupType"] = markupType
			if !detected {
				markupType = ""
			}
			metas := ctx.Repo.Repository.ComposeDocumentMetas(ctx)
			metas["BranchNameSubURL"] = ctx.Repo.BranchNameSubURL()
			ctx.Data["EscapeStatus"], ctx.Data["FileContent"], err = markupRender(ctx, &markup.RenderContext{
				Ctx:          ctx,
				Type:         markupType,
				RelativePath: ctx.Repo.TreePath,
				Links: markup.Links{
					Base:       ctx.Repo.RepoLink,
					BranchPath: ctx.Repo.BranchNameSubURL(),
					TreePath:   path.Dir(ctx.Repo.TreePath),
				},
				Metas:   metas,
				GitRepo: ctx.Repo.GitRepo,
			}, rd)
			if err != nil {
				ctx.ServerError("Render", err)
				return
			}
			// to prevent iframe load third-party url
			ctx.Resp.Header().Add("Content-Security-Policy", "frame-src 'self'")
		} else {
			buf, _ := io.ReadAll(rd)

			// The Open Group Base Specification: https://pubs.opengroup.org/onlinepubs/9699919799/basedefs/V1_chap03.html
			//   empty: 0 lines; "a": 1 incomplete-line; "a\n": 1 line; "a\nb": 1 line, 1 incomplete-line;
			// Forgejo uses the definition (like most modern editors):
			//   empty: 0 lines; "a": 1 line; "a\n": 1 line; "a\nb": 2 lines;
			//   When rendering, the last empty line is not rendered in U and isn't counted towards the number of lines.
			//   To tell users that the file not contains a trailing EOL, text with a tooltip is displayed in the file header.
			//   Trailing EOL is only considered if the file has content.
			// This NumLines is only used for the display on the UI: "xxx lines"
			if len(buf) == 0 {
				ctx.Data["NumLines"] = 0
			} else {
				hasNoTrailingEOL := !bytes.HasSuffix(buf, []byte{'\n'})
				ctx.Data["HasNoTrailingEOL"] = hasNoTrailingEOL

				numLines := bytes.Count(buf, []byte{'\n'})
				if hasNoTrailingEOL {
					numLines++
				}
				ctx.Data["NumLines"] = numLines
			}
			ctx.Data["NumLinesSet"] = true

			fileContent, lexerName, err := highlight.File(name, file.Language, buf)
			ctx.Data["LexerName"] = lexerName
			if err != nil {
				log.Error("highlight.File failed, fallback to plain text: %v", err)
				fileContent = highlight.PlainText(buf)
			}
			status := &charset.EscapeStatus{}
			statuses := make([]*charset.EscapeStatus, len(fileContent))
			for i, line := range fileContent {
				statuses[i], fileContent[i] = charset.EscapeControlHTML(line, ctx.Locale, charset.FileviewContext)
				status = status.Or(statuses[i])
			}
			ctx.Data["EscapeStatus"] = status
			ctx.Data["FileContent"] = fileContent
			ctx.Data["LineEscapeStatus"] = statuses
			ctx.Data["IsCitationFile"] = git.IsCitationFile(name)
		}
		if !fInfo.isLFSFile {
			if ctx.Repo.CanEnableEditor(ctx, ctx.Doer) {
				if lfsLock != nil && lfsLock.OwnerID != ctx.Doer.ID {
					ctx.Data["CanEditFile"] = false
					ctx.Data["EditFileTooltip"] = ctx.Tr("repo.editor.this_file_locked")
				} else {
					ctx.Data["CanEditFile"] = true
					ctx.Data["EditFileTooltip"] = ctx.Tr("repo.editor.edit_this_file")
				}
			} else if !ctx.Repo.IsViewBranch {
				ctx.Data["EditFileTooltip"] = ctx.Tr("repo.editor.must_be_on_a_branch")
			} else if !ctx.Repo.CanWriteToBranch(ctx, ctx.Doer, ctx.Repo.BranchName) {
				ctx.Data["EditFileTooltip"] = ctx.Tr("repo.editor.fork_before_edit")
			}
		}

	case fInfo.st.IsPDF():
		ctx.Data["IsPDFFile"] = true
	case fInfo.st.IsVideo():
		ctx.Data["IsVideoFile"] = true
	case fInfo.st.IsAudio():
		ctx.Data["IsAudioFile"] = true
	case fInfo.st.Is3DModel():
		ctx.Data["Is3DModelFile"] = true
		switch {
		case fInfo.st.IsGLB():
			ctx.Data["IsGLBFile"] = true
		case fInfo.st.IsSTL():
			ctx.Data["IsSTLFile"] = true
		case fInfo.st.IsGLTF():
			ctx.Data["IsGLTFFile"] = true
		case fInfo.st.IsOBJ():
			ctx.Data["IsOBJFile"] = true
		case fInfo.st.Is3MF():
			ctx.Data["Is3MFFile"] = true
		}
	case fInfo.st.IsImage() && (setting.UI.SVG.Enabled || !fInfo.st.IsSvgImage()):
		ctx.Data["IsImageFile"] = true
		ctx.Data["CanCopyContent"] = true
	default:
		if fInfo.fileSize >= setting.UI.MaxDisplayFileSize {
			ctx.Data["IsFileTooLarge"] = true
			break
		}

		if markupType := markup.Type(name); markupType != "" {
			rd := io.MultiReader(bytes.NewReader(buf), dataRc)
			ctx.Data["IsMarkup"] = true
			ctx.Data["MarkupType"] = markupType
			ctx.Data["EscapeStatus"], ctx.Data["FileContent"], err = markupRender(ctx, &markup.RenderContext{
				Ctx:          ctx,
				RelativePath: ctx.Repo.TreePath,
				Links: markup.Links{
					Base:       ctx.Repo.RepoLink,
					BranchPath: ctx.Repo.BranchNameSubURL(),
					TreePath:   path.Dir(ctx.Repo.TreePath),
				},
				Metas:   ctx.Repo.Repository.ComposeDocumentMetas(ctx),
				GitRepo: ctx.Repo.GitRepo,
			}, rd)
			if err != nil {
				ctx.ServerError("Render", err)
				return
			}
		}
	}

	ctx.Data["IsVendored"] = file.Vendored
	ctx.Data["IsGenerated"] = file.Generated

	if fInfo.st.IsImage() && !fInfo.st.IsSvgImage() {
		img, _, err := image.DecodeConfig(bytes.NewReader(buf))
		if err == nil {
			// There are Image formats go can't decode
			// Instead of throwing an error in that case, we show the size only when we can decode
			ctx.Data["ImageSize"] = fmt.Sprintf("%dx%dpx", img.Width, img.Height)
		}
	}

	if ctx.Repo.CanEnableEditor(ctx, ctx.Doer) {
		if lfsLock != nil && lfsLock.OwnerID != ctx.Doer.ID {
			ctx.Data["CanDeleteFile"] = false
			ctx.Data["DeleteFileTooltip"] = ctx.Tr("repo.editor.this_file_locked")
		} else {
			ctx.Data["CanDeleteFile"] = true
			ctx.Data["DeleteFileTooltip"] = ctx.Tr("repo.editor.delete_this_file")
		}
	} else if !ctx.Repo.IsViewBranch {
		ctx.Data["DeleteFileTooltip"] = ctx.Tr("repo.editor.must_be_on_a_branch")
	} else if !ctx.Repo.CanWriteToBranch(ctx, ctx.Doer, ctx.Repo.BranchName) {
		ctx.Data["DeleteFileTooltip"] = ctx.Tr("repo.editor.must_have_write_access")
	}
}

// Returns appropriate heading and detail markup for the given `funding.Errors`
// list.
//
// This function assumes that the list is nonempty.
func renderFundingErrors(locale translation.Locale, fundingErrs []error) (heading template.HTML, details []template.HTML) {
	if len(fundingErrs) == 1 {
		err := renderFundingError(locale, fundingErrs[0])
		heading = locale.Tr("funding.yaml_error.heading_one", err)
	} else {
		heading = locale.Tr("funding.yaml_error.heading_few")
		details = make([]template.HTML, 0, len(fundingErrs))
		for _, err := range fundingErrs {
			details = append(details, renderFundingError(locale, err))
		}
	}

	return heading, details
}

// Returns an appropriate user-facing message for the given funding error.
func renderFundingError(locale translation.Locale, err error) template.HTML {
	if unknownProviderErr, ok := errors.AsType[funding_service.UnknownProviderError](err); ok {
		return locale.Tr("funding.yaml_error.unknown_provider", unknownProviderErr.Name)
	} else if tooManyErr, ok := errors.AsType[funding_service.TooManyProvidersError](err); ok {
		return locale.TrPluralString(tooManyErr.TotalLimit, "funding.yaml_error.n_too_many_providers", tooManyErr.TotalLimit)
	} else if duplicateEntryErr, ok := errors.AsType[funding_service.DuplicateEntryError](err); ok {
		return locale.Tr("funding.yaml_error.duplicate_entry", duplicateEntryErr.Name, duplicateEntryErr.Value)
	} else if badInputErr, ok := errors.AsType[funding_service.BadInputError](err); ok {
		return locale.Tr("funding.yaml_error.bad_input", badInputErr.Name, badInputErr.Pattern.String())
	} else if duplicateYamlKeyErr, ok := errors.AsType[*funding_service.DuplicateYAMLKeyError](err); ok {
		return locale.Tr("funding.yaml_error.duplicate_yaml_key", duplicateYamlKeyErr.Key)
	} else if invalidYAMLErr, ok := errors.AsType[funding_service.InvalidYamlTypeError](err); ok {
		return locale.Tr("funding.yaml_error.invalid_yaml_type", invalidYAMLErr.Name)
	} else if notMappingErr, ok := errors.AsType[*funding_service.NotYAMLMappingError](err); ok {
		return locale.Tr("funding.yaml_error.not_yaml_mapping", notMappingErr.ShortTag)
	} else if parseErr, ok := errors.AsType[funding_service.CannotParseURLError](err); ok {
		return locale.Tr("funding.yaml_error.parse_url", parseErr.Name, parseErr.Err.Error())
	}
	return locale.Tr("funding.yaml_error.unknown", strings.TrimSpace(err.Error()))
}

func markupRender(ctx *context.Context, renderCtx *markup.RenderContext, input io.Reader) (escaped *charset.EscapeStatus, output template.HTML, err error) {
	markupRd, markupWr := io.Pipe()
	defer markupWr.Close()
	done := make(chan struct{})
	go func() {
		sb := &strings.Builder{}
		// We allow NBSP here this is rendered
		escaped, _ = charset.EscapeControlReader(markupRd, sb, ctx.Locale, charset.FileviewContext, charset.RuneNBSP)
		output = template.HTML(sb.String())
		close(done)
	}()
	err = markup.Render(renderCtx, input, markupWr)
	_ = markupWr.CloseWithError(err)
	<-done
	return escaped, output, err
}

func checkHomeCodeViewable(ctx *context.Context) {
	if len(ctx.Repo.Units) > 0 {
		if ctx.Repo.Repository.IsBeingCreated() {
			task, err := admin_model.GetMigratingTask(ctx, ctx.Repo.Repository.ID)
			if err != nil {
				if admin_model.IsErrTaskDoesNotExist(err) {
					ctx.Data["Repo"] = ctx.Repo
					ctx.Data["CloneAddr"] = ""
					ctx.Data["Failed"] = true
					ctx.HTML(http.StatusOK, tplMigrating)
					return
				}
				ctx.ServerError("models.GetMigratingTask", err)
				return
			}
			cfg, err := task.MigrateConfig()
			if err != nil {
				ctx.ServerError("task.MigrateConfig", err)
				return
			}

			ctx.Data["Repo"] = ctx.Repo
			ctx.Data["MigrateTask"] = task
			ctx.Data["CloneAddr"], _ = util.SanitizeURL(cfg.CloneAddr)
			ctx.Data["Failed"] = task.Status == structs.TaskStatusFailed
			ctx.HTML(http.StatusOK, tplMigrating)
			return
		}

		if ctx.IsSigned {
			// Set repo notification-status read if unread
			if err := activities_model.SetRepoReadBy(ctx, ctx.Repo.Repository.ID, ctx.Doer.ID); err != nil {
				ctx.ServerError("ReadBy", err)
				return
			}
		}

		var firstUnit *unit_model.Unit
		for _, repoUnit := range ctx.Repo.Units {
			if repoUnit.Type == unit_model.TypeCode {
				return
			}

			unit, ok := unit_model.Units[repoUnit.Type]
			if ok && (firstUnit == nil || !firstUnit.IsLessThan(unit)) && repoUnit.Type.CanBeDefault() {
				firstUnit = &unit
			}
		}

		if firstUnit != nil {
			ctx.Redirect(ctx.Repo.Repository.Link() + firstUnit.URI)
			return
		}
	}

	ctx.NotFound("Home", errors.New(ctx.Locale.TrString("units.error.no_unit_allowed_repo")))
}

// Home render repository home page
func Home(ctx *context.Context) {
	if setting.Other.EnableFeed {
		isFeed, _, showFeedType := feed.GetFeedType(ctx.Params(":reponame"), ctx.Req)
		if isFeed {
			if err := ctx.Repo.OpenGitRepo(ctx); err != nil { // a feed reads the history (#812)
				ctx.ServerError("OpenGitRepo", err)
				return
			}
			if ctx.Link == fmt.Sprintf("%s.%s", ctx.Repo.RepoLink, showFeedType) {
				feed.ShowRepoFeed(ctx, ctx.Repo.Repository, showFeedType)
				return
			}

			if ctx.Repo.Repository.IsEmpty {
				ctx.NotFound("MustBeNotEmpty", nil)
				return
			}

			if ctx.Repo.TreePath == "" {
				feed.ShowBranchFeed(ctx, ctx.Repo.Repository, showFeedType)
			} else {
				feed.ShowFileFeed(ctx, ctx.Repo.Repository, showFeedType)
			}
			return
		}
	}

	checkHomeCodeViewable(ctx)
	if ctx.Written() {
		return
	}

	if ctx.Repo.TreePath == "" && ctx.Repo.Repository.OriginalServiceType == structs.BitbucketDataCenterService {
		origin, err := repo_model.GetBitbucketOrigin(ctx, ctx.Repo.Repository.ID)
		if err != nil {
			ctx.ServerError("GetBitbucketOrigin", err)
			return
		}
		ctx.Data["BitbucketOrigin"] = origin
	}

	renderHomeCode(ctx)
}

// LastCommit returns lastCommit data for the provided branch/tag/commit and directory (in url) and filenames in body
func LastCommit(ctx *context.Context) {
	checkHomeCodeViewable(ctx)
	if ctx.Written() {
		return
	}

	view, err := files_service.OpenView(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.CommitID, ctx.Repo.TreePath, ctx.Locale.Language(), true)
	if err != nil {
		HandleGitError(ctx, "OpenView", err)
		return
	}
	defer view.Close()
	if view.Kind != git.ViewTree {
		ctx.NotFound("LastCommit", nil)
		return
	}
	renderDirectoryFiles(ctx, view)
	if ctx.Written() {
		return
	}

	var treeNames []string
	paths := make([]string, 0, 5)
	if len(ctx.Repo.TreePath) > 0 {
		treeNames = strings.Split(ctx.Repo.TreePath, "/")
		for i := range treeNames {
			paths = append(paths, strings.Join(treeNames[:i+1], "/"))
		}

		ctx.Data["HasParentPath"] = true
		if len(paths)-2 >= 0 {
			ctx.Data["ParentPath"] = "/" + paths[len(paths)-2]
		}
	}
	branchLink := ctx.Repo.RepoLink + "/src/" + ctx.Repo.BranchNameSubURL()
	ctx.Data["BranchLink"] = branchLink

	ctx.HTML(http.StatusOK, tplRepoViewList)
}

// viewFile is an entry of a folder with the last commit that changed it, nil when it wasn't found in time.
type viewFile struct {
	Entry  *git.ViewEntry
	Commit *git.Commit
}

func renderDirectoryFiles(ctx *context.Context, view *files_service.View) {
	ctx.Data["LastCommitLoaderURL"] = ctx.Repo.RepoLink + "/lastcommit/" + url.PathEscape(ctx.Repo.CommitID) + "/" + util.PathEscapeSegments(ctx.Repo.TreePath)

	files := make([]viewFile, len(view.Entries))
	for i, entry := range view.Entries {
		files[i] = viewFile{Entry: entry, Commit: view.Commit(entry.Commit)}
		if files[i].Commit == nil {
			ctx.Data["HasFilesWithoutLatestCommit"] = true
		}
	}
	ctx.Data["Files"] = files

	latestCommit := view.Commit(view.Latest)
	listed := []*git.Commit{latestCommit}
	for _, f := range files {
		listed = append(listed, f.Commit)
	}
	prefetchCommitLinks(ctx, listed...)
	if !loadLatestCommitData(ctx, latestCommit) {
		return
	}

	branchLink := ctx.Repo.RepoLink + "/src/" + ctx.Repo.BranchNameSubURL()
	treeLink := branchLink

	if len(ctx.Repo.TreePath) > 0 {
		treeLink += "/" + util.PathEscapeSegments(ctx.Repo.TreePath)
	}

	ctx.Data["TreeLink"] = treeLink
	ctx.Data["SSHDomain"] = setting.SSH.Domain
}

func renderLanguageStats(ctx *context.Context) {
	langs, err := repo_model.GetTopLanguageStats(ctx, ctx.Repo.Repository, 5)
	if err != nil {
		ctx.ServerError("Repo.GetTopLanguageStats", err)
		return
	}

	ctx.Data["LanguageStats"] = langs
}

func renderRepoTopics(ctx *context.Context) {
	topics, _, err := repo_model.FindTopics(ctx, &repo_model.FindTopicOptions{
		RepoID: ctx.Repo.Repository.ID,
	})
	if err != nil {
		ctx.ServerError("models.FindTopics", err)
		return
	}

	topicNames := make([]string, 0, len(topics))
	for _, t := range topics {
		topicNames = append(topicNames, t.Name)
	}
	ctx.Data["Topics"] = topicNames
}

func prepareOpenWithEditorApps(ctx *context.Context) {
	var tmplApps []map[string]any
	apps := setting.Config().Repository.OpenWithEditorApps.Value(ctx)
	if len(apps) == 0 {
		apps = setting.DefaultOpenWithEditorApps()
	}
	for _, app := range apps {
		schema, _, _ := strings.Cut(app.OpenURL, ":")
		var iconHTML template.HTML
		if schema == "vscode" || schema == "vscodium" || schema == "jetbrains" {
			iconHTML = svg.RenderHTML(fmt.Sprintf("gitea-open-with-%s", schema), 16, "tw-mr-2")
		} else {
			iconHTML = svg.RenderHTML("gitea-git", 16, "tw-mr-2") // TODO: it could support user's customized icon in the future
		}
		tmplApps = append(tmplApps, map[string]any{
			"DisplayName": app.DisplayName,
			"OpenURL":     app.OpenURL,
			"IconHTML":    iconHTML,
		})
	}
	ctx.Data["OpenWithEditorApps"] = tmplApps
}

func renderHomeCode(ctx *context.Context) {
	ctx.Data["PageIsViewCode"] = true
	ctx.Data["RepositoryUploadEnabled"] = setting.Repository.Upload.Enabled
	prepareOpenWithEditorApps(ctx)

	if ctx.Repo.Commit == nil || ctx.Repo.Repository.IsEmpty || ctx.Repo.Repository.IsBroken() {
		showEmpty := true
		var err error
		if ctx.Repo.GitRepo != nil {
			showEmpty, err = ctx.Repo.GitRepo.IsEmpty()
			if err != nil {
				log.Error("GitRepo.IsEmpty: %v", err)
				ctx.Repo.Repository.Status = repo_model.RepositoryBroken
				showEmpty = true
				ctx.Flash.Error(ctx.Tr("error.occurred"), true)
			}
		}
		if showEmpty {
			ctx.HTML(http.StatusOK, tplRepoEMPTY)
			return
		}

		// the repo is not really empty, so we should update the modal in database
		// such problem may be caused by:
		// 1) an error occurs during pushing/receiving.  2) the user replaces an empty git repo manually
		// and even more: the IsEmpty flag is deeply broken and should be removed with the UI changed to manage to cope with empty repos.
		// it's possible for a repository to be non-empty by that flag but still 500
		// because there are no branches - only tags -or the default branch is non-extant as it has been 0-pushed.
		ctx.Repo.Repository.IsEmpty = false
		if err = repo_model.UpdateRepositoryCols(ctx, ctx.Repo.Repository, "is_empty"); err != nil {
			ctx.ServerError("UpdateRepositoryCols", err)
			return
		}
		if err = repo_module.UpdateRepoSize(ctx, ctx.Repo.Repository); err != nil {
			ctx.ServerError("UpdateRepoSize", err)
			return
		}

		// the repo's IsEmpty has been updated, redirect to this page to make sure middlewares can get the correct values
		link := ctx.Link
		if ctx.Req.URL.RawQuery != "" {
			link += "?" + ctx.Req.URL.RawQuery
		}
		ctx.Redirect(link)
		return
	}

	title := ctx.Repo.Repository.FullName()
	if len(ctx.Repo.Repository.Description) > 0 {
		title += ": " + ctx.Repo.Repository.Description
	}
	ctx.Data["Title"] = title
	if strings.EqualFold(ctx.Link, ctx.Repo.RepoLink) {
		ctx.SetCanonicalURL(ctx.Repo.Repository.HTMLURL())
		ctx.SetRepoStructuredData(ctx.Repo.Repository, ctx.Repo.Owner)
	}

	// Get Topics of this repo
	renderRepoTopics(ctx)
	if ctx.Written() {
		return
	}

	// What the page shows of the path the user is looking at.
	// The root shows the number of commits, and a page that runs without the repository has nobody here to count
	// them: it is the number kept since the last push, or the Git pod counts it with the view.
	counted, kept := ctx.Repo.NoGitRepo && ctx.Repo.TreePath == "", false
	if counted {
		ctx.Repo.CommitsCount, kept = ctx.Repo.KeptCommitsCount()
	}
	var view *files_service.View
	var err error
	if counted && !kept {
		view, err = files_service.OpenCountedView(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.CommitID, ctx.Locale.Language())
	} else {
		view, err = files_service.OpenView(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.CommitID, ctx.Repo.TreePath, ctx.Locale.Language(), false)
	}
	if err != nil {
		HandleGitError(ctx, "OpenView", err)
		return
	}
	defer view.Close()

	if counted && !kept {
		if ctx.Repo.CommitsCount = view.Commits; view.Commits > 0 {
			ctx.Repo.KeepCommitsCount(view.Commits)
		} else if ctx.Repo.CommitsCount, err = ctx.Repo.GetCommitsCount(ctx); err != nil { // the view was read here
			ctx.ServerError("GetCommitsCount", err)
			return
		}
	}
	if counted {
		ctx.Data["CommitsCount"] = ctx.Repo.CommitsCount
	}

	checkOutdatedBranch(ctx)

	if ctx.Repo.TreePath == "" {
		for _, entry := range view.Entries {
			if git.IsCitationFile(entry.Name) {
				ctx.Data["CitationFile"] = entry.Name
				break
			}
		}
	}

	renderLanguageStats(ctx)
	if ctx.Written() {
		return
	}

	switch view.Kind {
	case git.ViewSubmodule:
		ctx.Redirect(git.Submodule{URL: view.URL}.ResolveUpstreamURL(ctx.Repo.Repository.HTMLURL()))
		return // technically ctx.Written() check below is fine, but this passes lint-single-response
	case git.ViewTree:
		renderDirectory(ctx, view)
	default:
		renderFile(ctx, view)
	}
	if ctx.Written() {
		return
	}

	if ctx.Doer != nil {
		if err := ctx.Repo.Repository.GetBaseRepo(ctx); err != nil {
			ctx.ServerError("GetBaseRepo", err)
			return
		}

		// If the repo is a mirror, don't display recently pushed branches.
		if ctx.Repo.Repository.IsMirror {
			goto PostRecentBranchCheck
		}

		// If pull requests aren't enabled for either the current repo, or its
		// base, don't display recently pushed branches.
		if !(ctx.Repo.Repository.AllowsPulls(ctx) ||
			(ctx.Repo.Repository.BaseRepo != nil && ctx.Repo.Repository.BaseRepo.AllowsPulls(ctx))) {
			goto PostRecentBranchCheck
		}

		// Find recently pushed new branches to *this* repo.
		branches, err := git_model.FindRecentlyPushedNewBranches(ctx, ctx.Repo.Repository.ID, ctx.Doer.ID, ctx.Repo.Repository.DefaultBranch)
		if err != nil {
			ctx.ServerError("FindRecentlyPushedBranches", err)
			return
		}

		// If this is not a fork, check if the signed in user has a fork, and
		// check branches there.
		if !ctx.Repo.Repository.IsFork {
			repo := repo_model.GetForkedRepo(ctx, ctx.Doer.ID, ctx.Repo.Repository.ID)
			if repo != nil {
				baseBranches, err := git_model.FindRecentlyPushedNewBranches(ctx, repo.ID, ctx.Doer.ID, repo.DefaultBranch)
				if err != nil {
					ctx.ServerError("FindRecentlyPushedBranches", err)
					return
				}
				branches = append(branches, baseBranches...)
			}
		}

		// Filter out branches that have no relation to the default branch of
		// the repository.
		var filteredBranches []*git_model.Branch
		for _, branch := range branches {
			repo, err := branch.GetRepo(ctx)
			if err != nil {
				continue
			}
			gitRepo, err := git.OpenRepository(ctx, repo.RepoPath())
			if err != nil {
				continue
			}
			defer gitRepo.Close()
			head, err := gitRepo.GetCommit(branch.CommitID)
			if err != nil {
				continue
			}
			defaultBranch, err := gitrepo.GetDefaultBranch(ctx, repo)
			if err != nil {
				continue
			}
			defaultBranchHead, err := gitRepo.GetCommit(defaultBranch)
			if err != nil {
				continue
			}

			hasMergeBase, err := head.HasPreviousCommit(defaultBranchHead.ID)
			if err != nil {
				continue
			}

			if hasMergeBase {
				filteredBranches = append(filteredBranches, branch)
			}
		}

		ctx.Data["RecentlyPushedNewBranches"] = filteredBranches
	}

PostRecentBranchCheck:
	var treeNames []string
	paths := make([]string, 0, 5)
	if len(ctx.Repo.TreePath) > 0 {
		treeNames = strings.Split(ctx.Repo.TreePath, "/")
		for i := range treeNames {
			paths = append(paths, strings.Join(treeNames[:i+1], "/"))
		}

		ctx.Data["HasParentPath"] = true
		if len(paths)-2 >= 0 {
			ctx.Data["ParentPath"] = "/" + paths[len(paths)-2]
		}
	}

	if ctx.Repo.Repository.IsFork && ctx.Repo.IsViewBranch && len(ctx.Repo.TreePath) == 0 && ctx.Repo.CanWriteToBranch(ctx, ctx.Doer, ctx.Repo.BranchName) {
		syncForkInfo, err := repo_service.GetSyncForkInfo(ctx, ctx.Repo.Repository, ctx.Repo.BranchName)
		if err != nil {
			ctx.ServerError("CanSync", err)
			return
		}

		if syncForkInfo.Allowed && !ctx.Repo.WritesLocked() {
			ctx.Data["CanSyncFork"] = true
			ctx.Data["ForkCommitsBehind"] = syncForkInfo.CommitsBehind
			ctx.Data["BaseBranchLink"] = fmt.Sprintf("%s/src/branch/%s", ctx.Repo.Repository.BaseRepo.HTMLURL(), util.PathEscapeSegments(ctx.Repo.BranchName))
		}
	}

	ctx.Data["Paths"] = paths

	branchLink := ctx.Repo.RepoLink + "/src/" + ctx.Repo.BranchNameSubURL()
	treeLink := branchLink
	if len(ctx.Repo.TreePath) > 0 {
		treeLink += "/" + util.PathEscapeSegments(ctx.Repo.TreePath)
	}
	ctx.Data["TreeLink"] = treeLink
	if ctx.Doer != nil && setting.IDEAvailable() {
		ctx.Data["IDELink"] = ctx.Repo.RepoLink + "/-/ide/" + strings.TrimPrefix(treeLink, ctx.Repo.RepoLink+"/src/")
	}
	ctx.Data["TreeNames"] = treeNames
	ctx.Data["BranchLink"] = branchLink
	ctx.Data["CodeIndexerDisabled"] = !setting.Indexer.RepoIndexerEnabled
	if setting.Indexer.RepoIndexerEnabled {
		ctx.Data["CodeIndexerUnavailable"] = !code_indexer.IsAvailable(ctx)
		ctx.Data["CodeSearchOptions"] = code_indexer.CodeSearchOptions
	} else {
		ctx.Data["CodeSearchOptions"] = git.GrepSearchOptions
	}
	ctx.HTML(http.StatusOK, tplRepoHome)
}

func checkOutdatedBranch(ctx *context.Context) {
	if !(ctx.Repo.IsAdmin() || ctx.Repo.IsOwner()) {
		return
	}

	if ctx.Repo.GitRepo == nil {
		return // the page took the branch's commit from the database, so there is nothing to compare
	}

	// get the head commit of the branch since ctx.Repo.CommitID is not always the head commit of `ctx.Repo.BranchName`
	commit, err := ctx.Repo.GitRepo.GetBranchCommit(ctx.Repo.BranchName)
	if err != nil {
		log.Error("GetBranchCommitID: %v", err)
		// Don't return an error page, as it can be rechecked the next time the user opens the page.
		return
	}

	dbBranch, err := git_model.GetBranch(ctx, ctx.Repo.Repository.ID, ctx.Repo.BranchName)
	if err != nil {
		log.Error("GetBranch: %v", err)
		// Don't return an error page, as it can be rechecked the next time the user opens the page.
		return
	}

	if dbBranch.CommitID != commit.ID.String() {
		ctx.Flash.Warning(ctx.Tr("warning.repository.out_of_sync"), true)
	}
}

// RenderUserCards render a page show users according the input template
func RenderUserCards(ctx *context.Context, total int, getter func(opts db.ListOptions) ([]*user_model.User, error), tpl base.TplName) {
	page := ctx.FormInt("page")
	if page <= 0 {
		page = 1
	}
	pager := context.NewPagination(total, setting.MaxUserCardsPerPage, page, 5)
	ctx.Data["Page"] = pager

	items, err := getter(db.ListOptions{
		Page:     pager.Paginater.Current(),
		PageSize: setting.MaxUserCardsPerPage,
	})
	if err != nil {
		ctx.ServerError("getter", err)
		return
	}
	ctx.Data["Cards"] = items

	ctx.HTML(http.StatusOK, tpl)
}

// Watchers render repository's watch users
func Watchers(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("repo.watchers")
	ctx.Data["CardsTitle"] = ctx.Tr("repo.watchers")
	ctx.Data["CardsNoneMsg"] = ctx.Tr("watch.list.none")
	ctx.Data["PageIsWatchers"] = true

	RenderUserCards(ctx, ctx.Repo.Repository.NumWatches, func(opts db.ListOptions) ([]*user_model.User, error) {
		return repo_model.GetRepoWatchers(ctx, ctx.Repo.Repository.ID, opts)
	}, tplWatchers)
}

// Stars render repository's starred users
func Stars(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("repo.stargazers")
	ctx.Data["CardsTitle"] = ctx.Tr("repo.stargazers")
	ctx.Data["CardsNoneMsg"] = ctx.Tr("stars.list.none")
	ctx.Data["PageIsStargazers"] = true
	RenderUserCards(ctx, ctx.Repo.Repository.NumStars, func(opts db.ListOptions) ([]*user_model.User, error) {
		return repo_model.GetStargazers(ctx, ctx.Repo.Repository, opts)
	}, tplWatchers)
}

// Forks render repository's forked users
func Forks(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("repo.forks")

	page := ctx.FormInt("page")
	if page <= 0 {
		page = 1
	}

	forks, total, err := repo_model.GetForks(ctx, ctx.Repo.Repository, ctx.Doer, db.ListOptions{
		Page:     page,
		PageSize: setting.MaxForksPerPage,
	})
	if err != nil {
		ctx.ServerError("GetForks", err)
		return
	}

	pager := context.NewPagination(int(total), setting.MaxForksPerPage, page, 5)
	ctx.Data["Page"] = pager

	for _, fork := range forks {
		if err = fork.LoadOwner(ctx); err != nil {
			ctx.ServerError("LoadOwner", err)
			return
		}
	}

	ctx.Data["Forks"] = forks

	ctx.HTML(http.StatusOK, tplForks)
}
