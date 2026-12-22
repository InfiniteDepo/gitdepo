// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	api "forgejo.org/modules/structs"
	"forgejo.org/services/auth"
	"forgejo.org/services/context"
	commitstatus_service "forgejo.org/services/repository/commitstatus"

	"xorm.io/builder"
)

// Bitbucket's build states and the commit status states they are stored as. Every state reads back as itself; a
// skipped status (no Bitbucket state) reads as SUCCESSFUL, since gitdepo's merge checks let it through.
var buildStates = map[string]api.CommitStatusState{
	"SUCCESSFUL": api.CommitStatusSuccess,
	"FAILED":     api.CommitStatusFailure,
	"INPROGRESS": api.CommitStatusPending,
	"CANCELLED":  api.CommitStatusError,
	"UNKNOWN":    api.CommitStatusWarning,
}

func buildState(s api.CommitStatusState) string {
	for k, v := range buildStates {
		if v == s {
			return k
		}
	}
	return "SUCCESSFUL" // skipped
}

// MaxLegacyRepos caps the repositories the legacy endpoints look at for one commit (a variable for tests).
var MaxLegacyRepos = 100

// BuildStatus is Bitbucket's RestBuildStatus; times are in milliseconds.
type BuildStatus struct {
	Key            string `json:"key"`
	State          string `json:"state"`
	URL            string `json:"url"`
	Name           string `json:"name"`
	Description    string `json:"description,omitempty"`
	CreatedDate    int64  `json:"createdDate"`
	UpdatedDate    int64  `json:"updatedDate"`
	ProjectKey     string `json:"projectKey,omitempty"`
	RepositorySlug string `json:"repositorySlug,omitempty"`
}

// BuildStats is Bitbucket's RestBuildStats.
type BuildStats struct {
	Successful int `json:"successful"`
	Failed     int `json:"failed"`
	InProgress int `json:"inProgress"`
	Cancelled  int `json:"cancelled"`
	Unknown    int `json:"unknown"`
}

func (s *BuildStats) add(state string) {
	switch state {
	case "SUCCESSFUL":
		s.Successful++
	case "FAILED":
		s.Failed++
	case "INPROGRESS":
		s.InProgress++
	case "CANCELLED":
		s.Cancelled++
	default:
		s.Unknown++
	}
}

// toBuildStatus answers a commit status; the key is the context, and gitdepo stores no separate name.
func toBuildStatus(s *git_model.CommitStatus, key, slug string) *BuildStatus {
	return &BuildStatus{
		Key:            s.Context,
		State:          buildState(s.State),
		URL:            s.TargetURL,
		Name:           s.Context,
		Description:    s.Description,
		CreatedDate:    s.CreatedUnix.AsTime().UnixMilli(),
		UpdatedDate:    s.UpdatedUnix.AsTime().UnixMilli(),
		ProjectKey:     key,
		RepositorySlug: slug,
	}
}

// buildStatusRequest is Bitbucket's RestBuildStatusSetRequest (the legacy endpoint sends the same fields).
type buildStatusRequest struct {
	Key         string `json:"key"`
	State       string `json:"state"`
	URL         string `json:"url"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Ref         string `json:"ref"`
	Parent      string `json:"parent"`
	BuildNumber string `json:"buildNumber"`
}

// readBuildStatus reads and checks a build status; legacy allows only the three states the legacy endpoint accepts.
func readBuildStatus(ctx *context.APIContext, legacy bool) (*git_model.CommitStatus, bool) {
	var req buildStatusRequest
	invalid := func(msg string) (*git_model.CommitStatus, bool) {
		ctx.Error(http.StatusBadRequest, "", msg)
		return nil, false
	}
	if err := json.NewDecoder(io.LimitReader(ctx.Req.Body, 64<<10)).Decode(&req); err != nil {
		return invalid("The request body is not a build status.")
	}
	state, ok := buildStates[req.State]
	if legacy && req.State != "SUCCESSFUL" && req.State != "FAILED" && req.State != "INPROGRESS" {
		ok = false
	}
	switch {
	case req.Key == "" || len(req.Key) > 255:
		return invalid("key is required and may have at most 255 characters.")
	case !ok:
		return invalid("state is not a valid build state.")
	case req.URL == "" || len(req.URL) > 450:
		return invalid("url is required and may have at most 450 characters.")
	case len(req.Name) > 255, len(req.BuildNumber) > 255, len(req.Parent) > 1024:
		return invalid("name, buildNumber or parent is too long.")
	case req.Ref != "" && (len(req.Ref) > 1024 || !strings.HasPrefix(req.Ref, "refs/")):
		return invalid("ref must start with refs/ and may have at most 1024 characters.")
	case hasControl(req.Key):
		return invalid("key may not hold control characters.")
	}
	return &git_model.CommitStatus{State: state, TargetURL: req.URL, Description: req.Description, Context: req.Key}, true
}

// TokenOnly refuses build status writes made with a password or through the reverse proxy: a browser can send those
// by itself, an access token it never does.
func TokenOnly(ctx *context.APIContext) {
	if a := ctx.Authentication(); a.IsPasswordAuthentication() || a.IsReverseProxyAuthentication() {
		ctx.Error(http.StatusUnauthorized, "", "Build statuses can only be written with an access token.")
	}
}

// repoProjectKey is the Bitbucket key of a repository's project, "" for a repository at the root of its owner.
func repoProjectKey(keys map[int64]string, repo *repo_model.Repository) string {
	if repo.GroupID == 0 {
		return ""
	}
	return projectKey(keys, repo.OwnerName, &repo_model.RepoGroup{ID: repo.GroupID, Name: repo.GroupName})
}

// buildCommit resolves the commit of a repository build status endpoint (a full commit ID or a ref name).
func buildCommit(ctx *context.APIContext) (string, bool) {
	c, ok := getCommit(ctx, ctx.Params("commitId"))
	if !ok {
		return "", false
	}
	return c.ID.String(), true
}

// GetBuildStatus answers the build status of one key on a commit.
func GetBuildStatus(ctx *context.APIContext) {
	key := ctx.FormString("key")
	if key == "" {
		ctx.Error(http.StatusBadRequest, "", "key is required.")
		return
	}
	sha, ok := buildCommit(ctx)
	if !ok {
		return
	}
	statuses, _, err := git_model.GetLatestCommitStatus(ctx, ctx.Repo().Repository.ID, sha, db.ListOptionsAll)
	if err != nil {
		serverError(ctx, "GetLatestCommitStatus", err)
		return
	}
	for _, s := range statuses {
		if s.Context == key {
			repo := ctx.Repo().Repository
			keys, err := repo_model.BitbucketProjectKeys(ctx, []int64{repo.GroupID})
			if err != nil {
				serverError(ctx, "BitbucketProjectKeys", err)
				return
			}
			ctx.JSON(http.StatusOK, toBuildStatus(s, repoProjectKey(keys, repo), repo.LowerName))
			return
		}
	}
	writeNotFound(ctx, exNoSuchEntity, fmt.Sprintf("No build status with key '%s' exists for commit %s.", key, sha))
}

// SetBuildStatus stores a build status of a commit as a commit status.
func SetBuildStatus(ctx *context.APIContext) {
	sha, ok := buildCommit(ctx)
	if !ok {
		return
	}
	status, ok := readBuildStatus(ctx, false)
	if !ok {
		return
	}
	if err := commitstatus_service.CreateCommitStatus(ctx, ctx.Repo().Repository, ctx.Doer(), sha, status); err != nil {
		serverError(ctx, "CreateCommitStatus", err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// DeleteBuildStatus removes the build status of one key on a commit.
func DeleteBuildStatus(ctx *context.APIContext) {
	key := ctx.FormString("key")
	if key == "" {
		ctx.Error(http.StatusBadRequest, "", "key is required.")
		return
	}
	sha, ok := buildCommit(ctx)
	if !ok {
		return
	}
	if err := commitstatus_service.DeleteCommitStatus(ctx, ctx.Repo().Repository, sha, key); err != nil {
		serverError(ctx, "DeleteCommitStatus", err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// legacyCommitID checks the full commit ID the legacy endpoints take.
func legacyCommitID(ctx *context.APIContext, id string) (string, bool) {
	id = strings.ToLower(id)
	if (len(id) != 40 && len(id) != 64) || strings.Trim(id, "0123456789abcdef") != "" {
		ctx.Error(http.StatusBadRequest, "", "commitId must be a full commit ID.")
		return "", false
	}
	return id, true
}

// legacyRepos loads the repositories (at most MaxLegacyRepos, none in the trash) that cond finds by `repo_id` and
// keeps those the request may read (write false) or write the code of. The cap applies after the SQL form of the
// access rule (accessible repositories and the token's filter), so repositories the caller can't see never take the
// places of its own; then each one gets the check RepoAccess makes for a repository endpoint, so a repository the
// caller can't see is never touched or reported. checked remembers the answer per repository ID (nil = refused)
// across calls of one request.
func legacyRepos(ctx *context.APIContext, table string, cond builder.Cond, write bool, checked map[int64]*repo_model.Repository) ([]*repo_model.Repository, error) {
	var task *actions_model.ActionTask
	doer := ctx.Doer()
	reducer := ctx.Reducer()
	visible := builder.And(builder.Eq{"`repository`.trashed_unix": 0}, reducer.RepoReadAccessFilter())
	switch {
	case doer != nil && doer.ID == user_model.ActionsUserID && ctx.Authentication().ActionsTaskID().Has():
		_, taskID := ctx.Authentication().ActionsTaskID().Get()
		var err error
		if task, err = actions_model.GetTaskByID(ctx, taskID); err != nil {
			return nil, err
		}
		// a job token reaches its own repository only
		visible = visible.And(builder.Eq{"`repository`.id": task.RepoID})
	case doer != nil && doer.IsAccessTokenBot():
		// an organization, project or repository token: its coverage is decided per repository below
	case doer != nil && doer.IsAdmin:
		// a site admin reaches every repository the token's filter allows
	case !write && doer != nil && doer.IsAuditor && auth.IsHeldByUser(ctx.Authentication()):
		// an auditor reads every repository (GetUserRepoReadPermission below), within the token's filter
	default:
		visible = visible.And(repo_model.AccessibleRepositoryCondition(doer, unit.TypeCode))
	}
	var ids []int64
	if err := db.GetEngine(ctx).Table(table).
		Where(cond.And(builder.In("repo_id", builder.Select("`repository`.id").From("`repository`").Where(visible)))).
		Distinct("repo_id").OrderBy("repo_id").Limit(MaxLegacyRepos).Find(&ids); err != nil {
		return nil, err
	}
	repos := make([]*repo_model.Repository, 0, len(ids))
	for _, id := range ids {
		if repo, ok := checked[id]; ok {
			if repo != nil {
				repos = append(repos, repo)
			}
			continue
		}
		checked[id] = nil
		repo, err := repo_model.GetRepositoryByID(ctx, id)
		if repo_model.IsErrRepoNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err := repo.LoadOwner(ctx); err != nil {
			return nil, err
		}
		var perm access_model.Permission
		switch {
		case task != nil:
			perm, err = access_model.GetActionRepoPermission(ctx, repo, task)
		case !write && auth.IsHeldByUser(ctx.Authentication()):
			perm, err = access_model.GetUserRepoReadPermission(ctx, repo, doer, ctx.Reducer())
		default:
			perm, err = access_model.GetUserRepoPermissionWithReducer(ctx, repo, doer, ctx.Reducer())
		}
		if err != nil {
			return nil, err
		}
		if write {
			// archived organizations are read-only, as for the repository endpoint
			if !perm.CanWrite(unit.TypeCode) || repo.Owner.IsOrganization() && repo.Owner.IsArchived {
				continue
			}
		} else if !perm.CanRead(unit.TypeCode) {
			continue
		}
		checked[id] = repo
		repos = append(repos, repo)
	}
	return repos, nil
}

// legacyStatuses loads the latest build status of each key on a commit in every repository the request may read.
func legacyStatuses(ctx *context.APIContext, sha string, checked map[int64]*repo_model.Repository) ([]*BuildStatus, error) {
	repos, err := legacyRepos(ctx, "commit_status", builder.Eq{"sha": sha}, false, checked)
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	pairs := make([]git_model.RepoSHA, 0, len(repos))
	groupIDs := make([]int64, 0, len(repos))
	for _, repo := range repos {
		pairs = append(pairs, git_model.RepoSHA{RepoID: repo.ID, SHA: sha})
		groupIDs = append(groupIDs, repo.GroupID)
	}
	byRepo, err := git_model.GetLatestCommitStatusForPairs(ctx, pairs)
	if err != nil {
		return nil, err
	}
	keys, err := repo_model.BitbucketProjectKeys(ctx, groupIDs)
	if err != nil {
		return nil, err
	}
	var out []*BuildStatus
	for _, repo := range repos {
		for _, s := range byRepo[repo.ID] {
			out = append(out, toBuildStatus(s, repoProjectKey(keys, repo), repo.LowerName))
		}
	}
	return out, nil
}

// statusOrder is the order of orderBy=STATUS: what needs attention first.
var statusOrder = map[string]int{"FAILED": 0, "CANCELLED": 1, "INPROGRESS": 2, "UNKNOWN": 3, "SUCCESSFUL": 4}

// LegacyListBuildStatuses lists the build statuses of a commit (build-status/1.0) across the repositories the request
// may read.
func LegacyListBuildStatuses(ctx *context.APIContext) {
	sha, ok := legacyCommitID(ctx, ctx.Params("commitId"))
	if !ok {
		return
	}
	statuses, err := legacyStatuses(ctx, sha, map[int64]*repo_model.Repository{})
	if err != nil {
		serverError(ctx, "legacyStatuses", err)
		return
	}
	newest := func(a, b *BuildStatus) int { return cmp.Compare(b.UpdatedDate, a.UpdatedDate) }
	switch strings.ToUpper(ctx.FormString("orderBy")) {
	case "OLDEST":
		slices.SortStableFunc(statuses, func(a, b *BuildStatus) int { return -newest(a, b) })
	case "STATUS":
		slices.SortStableFunc(statuses, func(a, b *BuildStatus) int {
			return cmp.Or(cmp.Compare(statusOrder[a.State], statusOrder[b.State]), newest(a, b))
		})
	default:
		slices.SortStableFunc(statuses, newest)
	}
	start, limit := pageParams(ctx)
	if start > len(statuses) {
		start = len(statuses)
	}
	ctx.JSON(http.StatusOK, newPage(statuses[start:min(len(statuses), start+limit+1)], start, limit))
}

// LegacySetBuildStatus stores a build status (build-status/1.0) in every repository the request may write the code
// of whose branch head is the commit. The legacy endpoint names no repository; a commit that is no branch head
// needs the repository endpoint.
func LegacySetBuildStatus(ctx *context.APIContext) {
	sha, ok := legacyCommitID(ctx, ctx.Params("commitId"))
	if !ok {
		return
	}
	repos, err := legacyRepos(ctx, "branch", builder.Eq{"commit_id": sha, "is_deleted": false}, true, map[int64]*repo_model.Repository{})
	if err != nil {
		serverError(ctx, "legacyRepos", err)
		return
	}
	repoEndpoint := fmt.Sprintf("Post the build status to /rest/api/1.0/projects/{projectKey}/repos/{repositorySlug}/commits/%s/builds instead.", sha)
	switch len(repos) {
	case 0:
		writeNotFound(ctx, exNoSuchCommit, fmt.Sprintf("Commit %s is not the head of a branch in a repository you can write to. %s", sha, repoEndpoint))
		return
	case 1:
	default:
		// never into several: a status in a fork or mirror could pass another repository's required check
		ctx.Error(http.StatusConflict, "", fmt.Sprintf("Commit %s is the head of a branch in several repositories you can write to. %s", sha, repoEndpoint))
		return
	}
	status, ok := readBuildStatus(ctx, true)
	if !ok {
		return
	}
	if err := commitstatus_service.CreateCommitStatus(ctx, repos[0], ctx.Doer(), sha, status); err != nil {
		serverError(ctx, "CreateCommitStatus", err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// LegacyBuildStats counts the build statuses of a commit by state.
func LegacyBuildStats(ctx *context.APIContext) {
	sha, ok := legacyCommitID(ctx, ctx.Params("commitId"))
	if !ok {
		return
	}
	statuses, err := legacyStatuses(ctx, sha, map[int64]*repo_model.Repository{})
	if err != nil {
		serverError(ctx, "legacyStatuses", err)
		return
	}
	var stats BuildStats
	for _, s := range statuses {
		stats.add(s.State)
	}
	ctx.JSON(http.StatusOK, stats)
}

// maxStatsCommits caps the commits of one stats request.
const maxStatsCommits = 100

// LegacyMultipleBuildStats counts the build statuses of several commits, keyed by commit ID.
func LegacyMultipleBuildStats(ctx *context.APIContext) {
	var ids []string
	if err := json.NewDecoder(io.LimitReader(ctx.Req.Body, 64<<10)).Decode(&ids); err != nil || len(ids) > maxStatsCommits {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("The request body must be a list of at most %d commit IDs.", maxStatsCommits))
		return
	}
	out := make(map[string]*BuildStats, len(ids))
	checked := map[int64]*repo_model.Repository{}
	for _, id := range ids {
		sha, ok := legacyCommitID(ctx, id)
		if !ok {
			return
		}
		statuses, err := legacyStatuses(ctx, sha, checked)
		if err != nil {
			serverError(ctx, "legacyStatuses", err)
			return
		}
		stats := &BuildStats{}
		for _, s := range statuses {
			stats.add(s.State)
		}
		out[sha] = stats
	}
	ctx.JSON(http.StatusOK, out)
}
