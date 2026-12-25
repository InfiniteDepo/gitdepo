// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package snippet serves the snippet pages.
package snippet

import (
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"

	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	snippet_model "forgejo.org/models/snippet"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/base"
	"forgejo.org/modules/git"
	"forgejo.org/modules/highlight"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/routers/common"
	shared_user "forgejo.org/routers/web/shared/user"
	"forgejo.org/services/context"
	snippet_service "forgejo.org/services/snippet"
)

const (
	tplList     base.TplName = "snippet/list"
	tplExplore  base.TplName = "snippet/explore"
	tplForm     base.TplName = "snippet/form"
	tplView     base.TplName = "snippet/view"
	tplHistory  base.TplName = "snippet/history"
	tplRevision base.TplName = "snippet/revision"

	historyPageSize = 50
)

// Enabled answers 404 while snippets are off.
func Enabled(ctx *context.Context) {
	if !setting.Snippets.Enabled {
		ctx.NotFound("snippets disabled", nil)
	}
}

// Assignment finds the snippet {id} of the context user and answers 404 unless the doer may see it.
func Assignment(ctx *context.Context) {
	s, err := snippet_model.GetSnippet(ctx, ctx.ContextUser.ID, ctx.ParamsInt64(":id"))
	if err == nil {
		s.Owner = ctx.ContextUser
		var ok bool
		if ok, err = snippet_model.CanRead(ctx, s, ctx.Doer); err == nil && !ok {
			err = snippet_model.ErrSnippetNotExist
		}
	}
	if err != nil {
		ctx.NotFoundOrServerError("GetSnippet", func(err error) bool { return errors.Is(err, util.ErrNotExist) }, err)
		return
	}
	canWrite, err := snippet_model.CanWrite(ctx, s.Owner, ctx.Doer)
	if err != nil {
		ctx.ServerError("CanWrite", err)
		return
	}
	ctx.Data["Snippet"], ctx.Data["CanWriteSnippet"] = s, canWrite
	ctx.Data["Title"] = s.Title
}

// MustWrite answers 404 unless the doer may change the snippet.
func MustWrite(ctx *context.Context) {
	if !ctx.Data["CanWriteSnippet"].(bool) {
		ctx.NotFound("snippet not writable", nil)
	}
}

func current(ctx *context.Context) *snippet_model.Snippet {
	return ctx.Data["Snippet"].(*snippet_model.Snippet)
}

// List shows the snippets of a user or an organization.
func List(ctx *context.Context) {
	shared_user.PrepareContextForProfileBigAvatar(ctx)
	shared_user.RenderUserHeader(ctx)
	if err := shared_user.LoadHeaderCount(ctx); err != nil {
		ctx.ServerError("LoadHeaderCount", err)
		return
	}
	ctx.Data["Title"] = ctx.Tr("snippets.title")
	ctx.Data["IsSnippetsPage"] = true
	if !search(ctx, ctx.ContextUser.ID) {
		return
	}
	canWrite, err := snippet_model.CanWrite(ctx, ctx.ContextUser, ctx.Doer)
	if err != nil {
		ctx.ServerError("CanWrite", err)
		return
	}
	ctx.Data["CanCreateSnippet"] = canWrite
	ctx.HTML(http.StatusOK, tplList)
}

// Explore shows the snippets the doer can see.
func Explore(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("explore")
	ctx.Data["PageIsExplore"], ctx.Data["PageIsExploreSnippets"] = true, true
	ctx.Data["UsersPageIsDisabled"] = setting.Service.Explore.DisableUsersPage
	ctx.Data["OrganizationsPageIsDisabled"] = setting.Service.Explore.DisableOrganizationsPage
	ctx.Data["CodePageIsDisabled"] = setting.Service.Explore.DisableCodePage
	ctx.Data["IsRepoIndexerEnabled"] = setting.Indexer.RepoIndexerEnabled
	if search(ctx, 0) {
		ctx.HTML(http.StatusOK, tplExplore)
	}
}

func search(ctx *context.Context, ownerID int64) bool {
	page := max(ctx.FormInt("page"), 1)
	snippets, count, err := snippet_model.Search(ctx, snippet_model.SearchOptions{
		ListOptions: db.ListOptions{Page: page, PageSize: setting.UI.ExplorePagingNum},
		OwnerID:     ownerID,
		Doer:        ctx.Doer,
	})
	if err != nil {
		ctx.ServerError("Search", err)
		return false
	}
	ctx.Data["Snippets"] = snippets
	pager := context.NewPagination(int(count), setting.UI.ExplorePagingNum, page, 5)
	pager.SetDefaultParams(ctx)
	ctx.Data["Page"] = pager
	return true
}

// owners are the owners the doer may create snippets for: themselves and the organizations where they may create
// repositories, unless archived.
func owners(ctx *context.Context) ([]*user_model.User, error) {
	orgs, err := organization.GetOrgsCanCreateRepoByUserID(ctx, ctx.Doer.ID)
	if err != nil {
		return nil, err
	}
	list := []*user_model.User{ctx.Doer}
	for _, org := range orgs {
		if !org.IsArchived {
			list = append(list, org.AsUser())
		}
	}
	return list, nil
}

// formFile is a file as the form shows it.
type formFile struct {
	Name, Content string
}

// readForm reads the posted files, with line ends as "\n"; a row with neither name nor content is left out, and
// addRow adds an empty one.
func readForm(ctx *context.Context, addRow bool) (title, description string, vis snippet_model.Visibility, rows []formFile, files []snippet_service.File) {
	title, description = ctx.FormTrim("title"), ctx.FormString("description")
	vis, _ = snippet_model.ParseVisibility(ctx.FormString("visibility"))
	names, contents := ctx.FormStrings("file_name"), ctx.FormStrings("file_content")
	for i, name := range names {
		var content string
		if i < len(contents) {
			content = strings.ReplaceAll(contents[i], "\r\n", "\n")
		}
		if name == "" && content == "" {
			continue
		}
		rows = append(rows, formFile{name, content})
		files = append(files, snippet_service.File{Name: name, Content: content})
	}
	if addRow || len(rows) == 0 {
		rows = append(rows, formFile{})
	}
	return title, description, vis, rows, files
}

func renderForm(ctx *context.Context, title, description string, vis snippet_model.Visibility, rows []formFile, errKey string) {
	ctx.Data["SnippetTitle"], ctx.Data["SnippetDescription"] = title, description
	ctx.Data["SnippetVisibility"], ctx.Data["Files"] = vis.String(), rows
	ctx.Data["AllowPublic"] = setting.Snippets.AllowPublic
	ctx.Data["MaxFiles"] = setting.Snippets.MaxFiles
	status := http.StatusOK
	if errKey != "" {
		ctx.Data["Err_Snippet"] = true
		ctx.Flash.Error(ctx.Tr(errKey), true)
		status = http.StatusUnprocessableEntity
	}
	ctx.HTML(status, tplForm)
}

// New shows the form for a new snippet.
func New(ctx *context.Context) {
	list, err := owners(ctx)
	if err != nil {
		ctx.ServerError("owners", err)
		return
	}
	ctx.Data["Title"] = ctx.Tr("snippets.new")
	ctx.Data["Owners"], ctx.Data["OwnerID"] = list, ctx.FormInt64("owner")
	renderForm(ctx, "", "", snippet_model.VisibilityPrivate, []formFile{{}}, "")
}

// NewPost creates a snippet.
func NewPost(ctx *context.Context) {
	list, err := owners(ctx)
	if err != nil {
		ctx.ServerError("owners", err)
		return
	}
	ownerID := ctx.FormInt64("owner")
	ctx.Data["Title"] = ctx.Tr("snippets.new")
	ctx.Data["Owners"], ctx.Data["OwnerID"] = list, ownerID
	addRow := ctx.FormString("add_file") != ""
	title, description, vis, rows, files := readForm(ctx, addRow)
	if addRow {
		renderForm(ctx, title, description, vis, rows, "")
		return
	}
	var owner *user_model.User
	for _, u := range list {
		if u.ID == ownerID {
			owner = u
		}
	}
	if owner == nil {
		renderForm(ctx, title, description, vis, rows, "snippets.error.owner")
		return
	}
	s := &snippet_model.Snippet{Title: title, Description: description, Visibility: vis}
	if err := snippet_service.Create(ctx, ctx.Doer, owner, s, files); err != nil {
		if invalid, ok := errors.AsType[snippet_service.ErrInvalid](err); ok {
			renderForm(ctx, title, description, vis, rows, invalid.Key)
		} else if errors.Is(err, util.ErrPermissionDenied) {
			renderForm(ctx, title, description, vis, rows, "snippets.error.owner")
		} else {
			ctx.ServerError("Create", err)
		}
		return
	}
	ctx.Redirect(s.Link())
}

// Edit shows the form for the snippet's files at its branch.
func Edit(ctx *context.Context) {
	s := current(ctx)
	var rows []formFile
	rev, err := snippet_service.OpenRevision(ctx, s, "")
	if err == nil {
		defer rev.Close()
		ctx.Data["LastCommitID"] = rev.Commit.ID.String()
		files, err := rev.EditableFiles()
		if invalid, ok := errors.AsType[snippet_service.ErrInvalid](err); ok { // the form would damage them
			ctx.Flash.Error(ctx.Tr(invalid.Key))
			ctx.Redirect(s.Link())
			return
		} else if err != nil {
			ctx.ServerError("EditableFiles", err)
			return
		}
		for _, f := range files {
			rows = append(rows, formFile{f.Name, f.Content})
		}
	} else if !git.IsErrNotExist(err) {
		ctx.ServerError("OpenRevision", err)
		return
	}
	if len(rows) == 0 {
		rows = []formFile{{}}
	}
	ctx.Data["IsEdit"] = true
	renderForm(ctx, s.Title, s.Description, s.Visibility, rows, "")
}

// EditPost commits the changed files and settings of the snippet.
func EditPost(ctx *context.Context) {
	s := current(ctx)
	lastCommit := ctx.FormString("last_commit")
	ctx.Data["IsEdit"], ctx.Data["LastCommitID"] = true, lastCommit
	addRow := ctx.FormString("add_file") != ""
	title, description, vis, rows, files := readForm(ctx, addRow)
	if addRow {
		renderForm(ctx, title, description, vis, rows, "")
		return
	}
	s.Title, s.Description, s.Visibility = title, description, vis
	if err := snippet_service.Update(ctx, ctx.Doer, s, files, ctx.FormString("message"), lastCommit); err != nil {
		if invalid, ok := errors.AsType[snippet_service.ErrInvalid](err); ok {
			renderForm(ctx, title, description, vis, rows, invalid.Key)
		} else if errors.Is(err, snippet_service.ErrChanged) {
			renderForm(ctx, title, description, vis, rows, "snippets.error.changed")
		} else if errors.Is(err, snippet_service.ErrBusy) {
			renderForm(ctx, title, description, vis, rows, "snippets.error.busy")
		} else {
			ctx.ServerError("Update", err)
		}
		return
	}
	ctx.Redirect(s.Link())
}

// DeletePost deletes the snippet.
func DeletePost(ctx *context.Context) {
	s := current(ctx)
	if err := snippet_service.Delete(ctx, ctx.Doer, s); errors.Is(err, snippet_service.ErrBusy) {
		ctx.Flash.Error(ctx.Tr("snippets.error.busy"))
		ctx.Redirect(s.Link())
		return
	} else if err != nil {
		ctx.ServerError("Delete", err)
		return
	}
	ctx.Flash.Success(ctx.Tr("snippets.deleted"))
	ctx.Redirect(s.Owner.HomeLink() + "/-/snippets")
}

// viewFile is a file of the view page.
type viewFile struct {
	*snippet_service.ViewFile
	Lines    []template.HTML
	Language string
}

// openRevision opens the revision {sha} (the branch for "" and "main"), answering 404 for an unknown one. With
// emptyOK, a snippet without a commit on its branch renders tpl instead (pushed to another branch only, or emptied).
func openRevision(ctx *context.Context, sha string, emptyOK base.TplName) *snippet_service.Revision {
	if sha == snippet_service.Branch {
		sha = ""
	}
	rev, err := snippet_service.OpenRevision(ctx, current(ctx), sha)
	if err != nil {
		if emptyOK != "" && sha == "" && git.IsErrNotExist(err) {
			ctx.HTML(http.StatusOK, emptyOK)
		} else {
			ctx.NotFoundOrServerError("OpenRevision", git.IsErrNotExist, err)
		}
		return nil
	}
	ctx.Data["Commit"] = rev.Commit
	return rev
}

// View shows the snippet's files at its branch, or at ?rev=.
func View(ctx *context.Context) {
	s := current(ctx)
	ctx.Data["CloneLink"], ctx.Data["PageIsSnippetFiles"] = s.CloneLink(), true
	rev := openRevision(ctx, ctx.FormString("rev"), tplView)
	if rev == nil {
		return
	}
	defer rev.Close()
	files, hidden, err := rev.Files()
	if err != nil {
		ctx.ServerError("Files", err)
		return
	}
	ctx.Data["FilesHidden"] = hidden
	views := make([]viewFile, 0, len(files))
	for _, f := range files {
		v := viewFile{ViewFile: f}
		if !f.TooLarge && !f.Binary {
			if v.Lines, v.Language, err = highlight.File(f.Name, "", f.Content); err != nil {
				log.Warn("highlight %s: %v", f.Name, err)
				v.Lines = highlight.PlainText(f.Content)
			}
		}
		views = append(views, v)
	}
	ctx.Data["Files"] = views
	ctx.HTML(http.StatusOK, tplView)
}

// Raw serves the file {filename} at the revision {sha} ("main" for the branch).
func Raw(ctx *context.Context) {
	rev := openRevision(ctx, ctx.Params(":sha"), "")
	if rev == nil {
		return
	}
	defer rev.Close()
	name := ctx.Params(":filename")
	blob := rev.Blob(name)
	if blob == nil {
		ctx.NotFound("Blob", nil)
		return
	}
	if err := common.ServeBlob(ctx.Base, name, blob, nil); err != nil {
		ctx.ServerError("ServeBlob", err)
	}
}

// History lists the revisions of the snippet.
func History(ctx *context.Context) {
	ctx.Data["PageIsSnippetRevisions"] = true
	rev := openRevision(ctx, "", tplHistory)
	if rev == nil {
		return
	}
	defer rev.Close()
	page := max(ctx.FormInt("page"), 1)
	commits, err := rev.History(page, historyPageSize+1)
	if err != nil {
		ctx.ServerError("History", err)
		return
	}
	if len(commits) > historyPageSize {
		commits, ctx.Data["NextPage"] = commits[:historyPageSize], strconv.Itoa(page+1)
	}
	if page > 1 {
		ctx.Data["PrevPage"] = strconv.Itoa(page - 1)
	}
	ctx.Data["Commits"] = commits
	ctx.HTML(http.StatusOK, tplHistory)
}

// Revision shows the changes of the revision {sha}.
func Revision(ctx *context.Context) {
	ctx.Data["PageIsSnippetRevisions"] = true
	rev := openRevision(ctx, ctx.Params(":sha"), "")
	if rev == nil {
		return
	}
	defer rev.Close()
	diff, cut, err := rev.Diff(ctx)
	if err != nil {
		ctx.ServerError("Diff", err)
		return
	}
	lines, _, err := highlight.File("revision.diff", "diff", diff)
	if err != nil {
		log.Warn("highlight the diff of snippet %d: %v", current(ctx).ID, err)
		lines = highlight.PlainText(diff)
	}
	ctx.Data["DiffLines"] = lines
	ctx.Data["DiffCut"] = cut
	ctx.HTML(http.StatusOK, tplRevision)
}
