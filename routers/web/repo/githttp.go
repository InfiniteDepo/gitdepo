// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"bytes"
	"compress/gzip"
	gocontext "context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	quota_model "forgejo.org/models/quota"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/routers/common"
	"forgejo.org/services/auth"
	"forgejo.org/services/context"
	"forgejo.org/services/gitpods"
	redirect_service "forgejo.org/services/redirect"
	repo_service "forgejo.org/services/repository"

	"github.com/go-chi/cors"
)

func HTTPGitEnabledHandler(ctx *context.Context) {
	if setting.Repository.DisableHTTPGit {
		ctx.Resp.WriteHeader(http.StatusForbidden)
		_, _ = ctx.Resp.Write([]byte("Interacting with repositories by HTTP protocol is not allowed"))
	}
}

func CorsHandler() func(next http.Handler) http.Handler {
	if setting.Repository.AccessControlAllowOrigin != "" {
		return cors.Handler(cors.Options{
			AllowedOrigins: []string{setting.Repository.AccessControlAllowOrigin},
			AllowedHeaders: []string{"Content-Type", "Authorization", "User-Agent"},
		})
	}
	return func(next http.Handler) http.Handler {
		return next
	}
}

// httpBase implementation git smart HTTP protocol
func httpBase(ctx *context.Context) *serviceHandler {
	username := ctx.Params(":username")
	reponame := strings.TrimSuffix(ctx.Params(":reponame"), ".git")

	if ctx.FormString("go-get") == "1" {
		context.EarlyResponseForGoGetMeta(ctx)
		return nil
	}

	var isPull, receivePack bool
	service := ctx.FormString("service")
	if service == "git-receive-pack" ||
		strings.HasSuffix(ctx.Req.URL.Path, "git-receive-pack") {
		isPull = false
		receivePack = true
	} else if service == "git-upload-pack" ||
		strings.HasSuffix(ctx.Req.URL.Path, "git-upload-pack") {
		isPull = true
	} else if service == "git-upload-archive" ||
		strings.HasSuffix(ctx.Req.URL.Path, "git-upload-archive") {
		isPull = true
	} else {
		isPull = ctx.Req.Method == "GET" || ctx.Req.Method == "HEAD"
	}

	var accessMode perm.AccessMode
	if isPull {
		accessMode = perm.AccessModeRead
	} else {
		accessMode = perm.AccessModeWrite
	}

	if s := setting.GetMaintenance(ctx); !isPull && s.ReadOnly() {
		ctx.PlainText(http.StatusServiceUnavailable, s.Refusal())
		return nil
	}

	isWiki := false
	unitType := unit.TypeCode

	// a Bitbucket clone path /scm/<key>/<slug>.git: the slug is the whole name, it has no wiki
	bitbucketKey := ctx.Params(":bitbucketkey")
	var bitbucketRepo *repo_model.Repository
	if bitbucketKey != "" {
		// visible before anything else is said about it, e.g. that its owner is inactive
		r, err := repo_model.GetRepositoryByBitbucketPath(ctx, bitbucketKey, reponame)
		if err == nil {
			r, err = visibleRepository(ctx, r, isPull)
		}
		if repo_model.IsErrRepoNotExist(err) {
			if !ctx.IsSigned { // what a hidden repository answers
				ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitdepo"`)
				ctx.Error(http.StatusUnauthorized)
			} else {
				ctx.PlainText(http.StatusNotFound, "Repository not found")
			}
			return nil
		} else if err != nil {
			ctx.ServerError("GetRepositoryByBitbucketPath", err)
			return nil
		}
		bitbucketRepo, ctx.ContextUser = r, r.Owner
		username, reponame = r.OwnerName, r.Name
	} else if strings.HasSuffix(reponame, ".wiki") {
		isWiki = true
		unitType = unit.TypeWiki
		reponame = reponame[:len(reponame)-5]
	}

	owner := ctx.ContextUser
	if !owner.IsOrganization() && !owner.IsActive {
		ctx.PlainText(http.StatusForbidden, "Repository cannot be accessed. You cannot push or open issues/pull-requests.")
		return nil
	}

	repoExist := true
	var repo *repo_model.Repository
	var err error
	groupName := ctx.Params(":groupname")
	if bitbucketRepo != nil {
		repo = bitbucketRepo
	} else if groupName != "" {
		repo, err = visibleGroupRepository(ctx, owner, groupName, reponame, isPull)
	} else {
		repo, err = repo_model.GetRepositoryByName(ctx, owner.ID, reponame)
	}
	if err != nil {
		if !repo_model.IsErrRepoNotExist(err) {
			ctx.ServerError("GetRepositoryByName", err)
			return nil
		}

		switch {
		case bitbucketRepo != nil: // no redirects for Bitbucket paths
		case groupName == "":
			if redirectRepoID, err := redirect_service.LookupRepoRedirect(ctx, ctx.Doer, owner.ID, reponame); err == nil {
				context.RedirectToRepo(ctx.Base, redirectRepoID)
				return nil
			}
		default:
			if redirectRepo, err := redirect_service.LookupGroupRepoRedirect(ctx, ctx.Doer, ctx.Authentication.Reducer(), owner, groupName, reponame); err == nil {
				context.RedirectToRepo(ctx.Base, redirectRepo.ID)
				return nil
			}
		}
		repoExist = false
	}

	// Don't allow pushing if the repo is archived
	if repoExist && repo.IsArchived && !isPull {
		ctx.PlainText(http.StatusForbidden, "This repo is archived. You can view files and clone it, but cannot push or open issues/pull-requests.")
		return nil
	}

	// Only public pull don't need auth.
	isPublicPull := repoExist && !repo.IsPrivate && isPull
	var (
		askAuth = !isPublicPull || setting.Service.RequireSignInView
		environ []string
	)

	// don't allow anonymous pulls if organization is not public
	if isPublicPull {
		if err := repo.LoadOwner(ctx); err != nil {
			ctx.ServerError("LoadOwner", err)
			return nil
		}

		askAuth = askAuth || (repo.Owner.Visibility != structs.VisibleTypePublic)
	}

	// check access
	if askAuth {
		// rely on the results of Contexter
		if !ctx.IsSigned {
			// TODO: support digit auth - which would be Authorization header with digit
			ctx.Resp.Header().Set("WWW-Authenticate", `Basic realm="gitdepo"`)
			ctx.Error(http.StatusUnauthorized)
			return nil
		}

		// a refused push of a signed-in user is recorded; git's first, anonymous round trip is not
		refused := func(reason string) {
			if receivePack && repo != nil {
				repo_model.RecordPushRefused(ctx, repo, reason, "")
			}
		}

		if isWiki {
			context.CheckWikiScopedToken(ctx, repo, auth_model.GetScopeLevelFromAccessMode(accessMode))
		} else {
			context.CheckRepoScopedToken(ctx, repo, auth_model.GetScopeLevelFromAccessMode(accessMode))
		}
		if ctx.Written() {
			refused("permission")
			return nil
		}

		if ctx.Authentication.IsPasswordAuthentication() {
			_, err = auth_model.GetTwoFactorByUID(ctx, ctx.Doer.ID)
			if err == nil {
				// TODO: This response should be changed to "invalid credentials" for security reasons once the expectation behind it (creating an app token to authenticate) is properly documented
				ctx.PlainText(http.StatusUnauthorized, "Users with two-factor authentication enabled cannot perform HTTP/HTTPS operations via plain username and password. Please create and use a personal access token on the user settings page")
				return nil
			} else if !auth_model.IsErrTwoFactorNotEnrolled(err) {
				ctx.ServerError("IsErrTwoFactorNotEnrolled", err)
				return nil
			}
		}

		if !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin {
			ctx.PlainText(http.StatusForbidden, "Your account is disabled.")
			return nil
		}

		environ = []string{
			private.EnvRepoUsername + "=" + username,
			private.EnvRepoName + "=" + reponame,
			private.EnvPusherName + "=" + ctx.Doer.Name,
			private.EnvPusherID + fmt.Sprintf("=%d", ctx.Doer.ID),
			private.EnvAppURL + "=" + setting.AppURL,
		}

		if repoExist {
			if !isWiki {
				// Because of special ref "refs/for" .. , need delay write permission check
				accessMode = perm.AccessModeRead
			}

			// isPull, not accessMode: accessMode is lowered to read for pushes above.
			p, task, err := gitRepoPermission(ctx, repo, isPull)
			if err != nil {
				ctx.ServerError("gitRepoPermission", err)
				return nil
			}
			if task != nil {
				if !p.CanAccess(accessMode, unitType) {
					refused("permission")
					ctx.PlainText(http.StatusForbidden, "User permission denied")
					return nil
				}

				environ = append(environ, fmt.Sprintf("%s=%d", private.EnvActionTaskID, task.ID))
			} else if !p.CanAccess(accessMode, unitType) {
				refused("permission")
				auth.RecordTwoFactorBlockedMember(ctx, ctx.Doer, owner)
				ctx.PlainText(http.StatusNotFound, "Repository not found")
				return nil
			}

			if !isPull && repo.IsMirror {
				ctx.PlainText(http.StatusForbidden, "mirror repository is read-only")
				return nil
			}
		}

		// The size limit of the owner's personal repositories refuses every push, one that only deletes too, in
		// the ref advertisement already; push-to-create only in the doer's own namespace (PushCreateRepo refuses
		// the others).
		if receivePack && (repoExist || ctx.Doer.ID == owner.ID) {
			if l, err := quota_model.GetPersonalRepoLimit(ctx, owner.ID); err != nil {
				ctx.ServerError("GetPersonalRepoLimit", err)
				return nil
			} else if l.Reached() {
				log.Warn("Personal repository size limit reached for %s (%d of %d bytes): HTTP push to %s refused", owner.Name, l.Used, l.Limit, reponame)
				refused("size_lock")
				refuseGitPush(ctx, l.MessageFor(ctx.Doer.ID, owner.ID))
				return nil
			}
		}

		if !ctx.Doer.KeepEmailPrivate {
			environ = append(environ, private.EnvPusherEmail+"="+ctx.Doer.Email)
		}

		if isWiki {
			environ = append(environ, private.EnvRepoIsWiki+"=true")
		} else {
			environ = append(environ, private.EnvRepoIsWiki+"=false")
		}
	}

	if !repoExist {
		auth.RecordTwoFactorBlockedMember(ctx, ctx.Doer, owner)
		if !receivePack {
			ctx.PlainText(http.StatusNotFound, "Repository not found")
			return nil
		}

		// you cannot send wiki operation before create the repository, nor create one in a project or by a Bitbucket path
		if isWiki || groupName != "" || bitbucketRepo != nil {
			ctx.PlainText(http.StatusNotFound, "Repository not found")
			return nil
		}

		if owner.IsOrganization() && !setting.Repository.EnablePushCreateOrg {
			ctx.PlainText(http.StatusForbidden, "Push to create is not enabled for organizations.")
			return nil
		}
		if !owner.IsOrganization() && !setting.Repository.EnablePushCreateUser {
			ctx.PlainText(http.StatusForbidden, "Push to create is not enabled for users.")
			return nil
		}

		// refused before git sends anything, so that the push shows why; only in the doer's own namespace, as
		// PushCreateRepo refuses others anyway and the answer would tell which users are admins
		if ctx.Doer.ID == owner.ID {
			if err := repo_module.CheckPersonalRepoPolicy(ctx, ctx.Doer, owner, setting.Repository.DefaultPushCreatePrivate || setting.Repository.ForcePrivate); err != nil {
				refuseGitPush(ctx, err.Error())
				return nil
			}
		}
		// a share still being prepared (a new Azure storage account) is refused in the advertisement, where git shows
		// why, to whoever may create the repository there; the upload is refused with 503 by the creation
		if ctx.Req.Method == http.MethodGet && setting.RepoStorage.Layout == setting.RepoStorageByID {
			mayCreate := ctx.Doer.ID == owner.ID || ctx.Doer.IsAdmin
			if !mayCreate && owner.IsOrganization() {
				if mayCreate, err = organization.CanCreateOrgRepo(ctx, owner.ID, ctx.Doer.ID); err != nil {
					ctx.ServerError("CanCreateOrgRepo", err)
					return nil
				}
			}
			if mayCreate {
				if err := repostorage.GetProvider().CreateShare(ctx, repo_model.ByIDShare(owner, nil)); repostorage.IsErrShareNotReady(err) {
					refuseGitPush(ctx, err.Error())
					return nil
				}
			}
		}

		// Return dummy payload if GET receive-pack
		if ctx.Req.Method == http.MethodGet {
			dummyInfoRefs(ctx)
			return nil
		}

		repo, err = repo_service.PushCreateRepo(ctx, ctx.Doer, owner, reponame)
		if errors.As(err, &repo_module.ErrPersonalRepoPolicy{}) || errors.As(err, &quota_model.ErrPersonalRepoLimit{}) {
			refuseGitPush(ctx, err.Error())
			return nil
		}
		if repostorage.IsErrShareNotReady(err) {
			ctx.Resp.Header().Set("Retry-After", strconv.Itoa(repostorage.ShareNotReadyRetryAfter))
			ctx.PlainText(http.StatusServiceUnavailable, repostorage.ShareNotReadyMessage)
			return nil
		}
		if err != nil {
			log.Error("pushCreateRepo: %v", err)
			ctx.Status(http.StatusNotFound)
			return nil
		}
	}

	if isWiki {
		// Ensure the wiki is enabled before we allow access to it
		if _, err := repo.GetUnit(ctx, unit.TypeWiki); err != nil {
			if repo_model.IsErrUnitTypeNotExist(err) {
				ctx.PlainText(http.StatusForbidden, "repository wiki is disabled")
				return nil
			}
			log.Error("Failed to get the wiki unit in %-v Error: %v", repo, err)
			ctx.ServerError("GetUnit(UnitTypeWiki) for "+repo.FullName(), err)
			return nil
		}
	}

	environ = append(environ, private.EnvRepoID+fmt.Sprintf("=%d", repo.ID))
	environ = append(environ, repo_module.AuditEnvironment(ctx)...)

	ctx.Req.URL.Path = strings.ToLower(ctx.Req.URL.Path) // blue: In case some repo name has upper case name

	return &serviceHandler{repo, isWiki, environ}
}

// gitRepoPermission is the permission of a git request on the repository: a job token's from its task (returned
// too), else the requester's, with the read permission for pulls held by a user (which raises auditors).
func gitRepoPermission(ctx *context.Context, repo *repo_model.Repository, isPull bool) (access_model.Permission, *actions_model.ActionTask, error) {
	if hasTaskID, taskID := ctx.Authentication.ActionsTaskID().Get(); hasTaskID {
		task, err := actions_model.GetTaskByID(ctx, taskID)
		if err != nil {
			return access_model.Permission{}, nil, err
		}
		p, err := access_model.GetActionRepoPermission(ctx, repo, task)
		return p, task, err
	}
	if isPull && auth.IsHeldByUser(ctx.Authentication) {
		p, err := access_model.GetUserRepoReadPermission(ctx, repo, ctx.Doer, nil)
		return p, nil, err
	}
	p, err := access_model.GetUserRepoPermission(ctx, repo, ctx.Doer)
	return p, nil, err
}

// visibleGroupRepository returns the repository in a project if the request may see it, with the permission the
// request is later checked with. A hidden repository is not found, before any message about it.
func visibleGroupRepository(ctx *context.Context, owner *user_model.User, groupName, repoName string, isPull bool) (*repo_model.Repository, error) {
	repo, err := repo_model.GetRepositoryByPath(ctx, owner.ID, groupName, repoName)
	if err != nil {
		return nil, err
	}
	repo.Owner = owner
	return visibleRepository(ctx, repo, isPull)
}

// visibleRepository returns the repository if the request may see it, else ErrRepoNotExist.
func visibleRepository(ctx *context.Context, repo *repo_model.Repository, isPull bool) (*repo_model.Repository, error) {
	p, _, err := gitRepoPermission(ctx, repo, isPull)
	if err != nil {
		return nil, err
	}
	if !p.HasAccess() {
		return nil, repo_model.ErrRepoNotExist{OwnerName: repo.OwnerName, Name: repo.Name}
	}
	return repo, nil
}

var (
	infoRefsCache []byte
	infoRefsOnce  sync.Once
)

func dummyInfoRefs(ctx *context.Context) {
	infoRefsOnce.Do(func() {
		tmpDir, err := os.MkdirTemp(os.TempDir(), "gitea-info-refs-cache")
		if err != nil {
			log.Error("Failed to create temp dir for git-receive-pack cache: %v", err)
			return
		}

		defer func() {
			if err := util.RemoveAll(tmpDir); err != nil {
				log.Error("RemoveAll: %v", err)
			}
		}()

		if err := git.InitRepository(ctx, tmpDir, true, git.Sha1ObjectFormat.Name()); err != nil {
			log.Error("Failed to init bare repo for git-receive-pack cache: %v", err)
			return
		}

		refs, _, err := git.NewCommand(ctx, "receive-pack", "--stateless-rpc", "--advertise-refs", ".").RunStdBytes(&git.RunOpts{Dir: tmpDir})
		if err != nil {
			log.Error(fmt.Sprintf("%v - %s", err, string(refs)))
		}

		log.Debug("populating infoRefsCache: \n%s", string(refs))
		infoRefsCache = refs
	})

	ctx.RespHeader().Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	ctx.RespHeader().Set("Pragma", "no-cache")
	ctx.RespHeader().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
	ctx.RespHeader().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	_, _ = ctx.Write(packetWrite("# service=git-receive-pack\n"))
	_, _ = ctx.Write([]byte("0000"))
	_, _ = ctx.Write(infoRefsCache)
}

// refuseGitPush refuses a push so that git shows msg: as an error line of the ref advertisement (GET info/refs),
// else as a plain 403.
func refuseGitPush(ctx *context.Context, msg string) {
	if ctx.Req.Method != http.MethodGet {
		ctx.PlainText(http.StatusForbidden, msg)
		return
	}
	ctx.RespHeader().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	_, _ = ctx.Write(packetWrite("# service=git-receive-pack\n"))
	_, _ = ctx.Write([]byte("0000"))
	_, _ = ctx.Write(packetWrite("ERR " + msg + "\n"))
}

type serviceHandler struct {
	repo    *repo_model.Repository
	isWiki  bool
	environ []string
}

func (h *serviceHandler) getRepoDir() string {
	if h.isWiki {
		return h.repo.WikiPath()
	}
	return h.repo.RepoPath()
}

// getStorageFolder is the folder of getRepoDir on the repository's share, for its Git pod.
func (h *serviceHandler) getStorageFolder() string {
	if h.isWiki {
		return repostorage.WikiPath(h.repo.StorageFolder)
	}
	return h.repo.StorageFolder
}

// gitPod reports whether git for the repository runs in its project's Git pod (gitpods.Use: once the controller made
// it, woken first when it was scaled to zero); otherwise git runs here on the share's own mount, as with Git pods off.
// done ends the request's activity on the share. An error is a Git pod that couldn't be woken.
func (h *serviceHandler) gitPod(ctx gocontext.Context) (inPod bool, done func(), err error) {
	if !gitpod.Routed(h.repo.StorageShare) {
		return false, func() {}, nil
	}
	return gitpods.Use(ctx, h.repo.StorageShare)
}

// refuseGitPod answers a git request whose project Git pod can't be reached, so that git shows why.
func refuseGitPod(ctx *context.Context, service string) {
	ctx.Resp.Header().Set("Retry-After", strconv.Itoa(gitpod.UnavailableRetryAfter))
	// at the ref advertisement git shows the text of a push refusal only as an ERR line; later it is a plain 503
	if service == "receive-pack" && ctx.Req.Method == http.MethodGet {
		refuseGitPush(ctx, gitpod.UnavailableMessage)
		return
	}
	ctx.PlainText(http.StatusServiceUnavailable, gitpod.UnavailableMessage)
}

func setHeaderNoCache(ctx *context.Context) {
	ctx.Resp.Header().Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	ctx.Resp.Header().Set("Pragma", "no-cache")
	ctx.Resp.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

func setHeaderCacheForever(ctx *context.Context) {
	now := time.Now().Unix()
	expires := now + 31536000
	ctx.Resp.Header().Set("Date", fmt.Sprintf("%d", now))
	ctx.Resp.Header().Set("Expires", fmt.Sprintf("%d", expires))
	ctx.Resp.Header().Set("Cache-Control", "public, max-age=31536000")
}

func containsParentDirectorySeparator(v string) bool {
	if !strings.Contains(v, "..") {
		return false
	}
	return slices.Contains(strings.FieldsFunc(v, isSlashRune), "..")
}

func isSlashRune(r rune) bool { return r == '/' || r == '\\' }

func (h *serviceHandler) sendFile(ctx *context.Context, contentType, file string) {
	if containsParentDirectorySeparator(file) {
		log.Error("request file path contains invalid path: %v", file)
		ctx.Resp.WriteHeader(http.StatusBadRequest)
		return
	}
	reqFile := filepath.Join(h.getRepoDir(), file)

	fi, err := os.Stat(reqFile)
	if os.IsNotExist(err) {
		ctx.Resp.WriteHeader(http.StatusNotFound)
		return
	}

	ctx.Resp.Header().Set("Content-Type", contentType)
	ctx.Resp.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
	// http.TimeFormat required a UTC time, refer to https://pkg.go.dev/net/http#TimeFormat
	ctx.Resp.Header().Set("Last-Modified", fi.ModTime().UTC().Format(http.TimeFormat))
	http.ServeFile(ctx.Resp, ctx.Req, reqFile)
}

// one or more key=value pairs separated by colons
var safeGitProtocolHeader = regexp.MustCompile(`^[0-9a-zA-Z]+=[0-9a-zA-Z]+(:[0-9a-zA-Z]+=[0-9a-zA-Z]+)*$`)

func prepareGitCmdWithAllowedService(ctx *context.Context, service string) (*git.Command, error) {
	if service == "receive-pack" {
		return git.NewCommand(ctx, "receive-pack"), nil
	}
	if service == "upload-pack" {
		return git.NewCommand(ctx, "upload-pack"), nil
	}

	return nil, fmt.Errorf("service %q is not allowed", service)
}

func serviceRPC(ctx *context.Context, h *serviceHandler, service string) {
	defer func() {
		if err := ctx.Req.Body.Close(); err != nil {
			log.Error("serviceRPC: Close: %v", err)
		}
	}()

	expectedContentType := fmt.Sprintf("application/x-git-%s-request", service)
	if ctx.Req.Header.Get("Content-Type") != expectedContentType {
		log.Error("Content-Type (%q) doesn't match expected: %q", ctx.Req.Header.Get("Content-Type"), expectedContentType)
		ctx.Resp.WriteHeader(http.StatusUnauthorized)
		return
	}

	cmd, err := prepareGitCmdWithAllowedService(ctx, service)
	if err != nil {
		log.Error("Failed to prepareGitCmdWithService: %v", err)
		ctx.Resp.WriteHeader(http.StatusUnauthorized)
		return
	}

	// before the slot and the locks: waking a Git pod scaled to zero can take a while, and reads nothing of the body
	inPod, done, err := h.gitPod(ctx)
	defer done()
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("Git pod of %s: %v", h.repo.StorageShare, err)
			refuseGitPod(ctx, service)
		}
		return
	}

	release := acquireGitOperation(ctx)
	if release == nil {
		return
	}
	defer release()

	var runCtx gocontext.Context = ctx
	if service == "receive-pack" {
		// a storage switch waits for the push, and the push goes to where the repository is once it may
		held, unlock, err := repo_module.LockWrite(ctx, h.repo)
		if err != nil {
			if repo_model.IsErrSwitchingStorage(err) {
				refuseSwitching(ctx, err)
			} else if ctx.Err() == nil {
				log.Error("Lock the repository for a push: %v", err)
				ctx.Resp.WriteHeader(http.StatusInternalServerError)
			}
			return
		}
		defer unlock()
		// git runs with the hold: a lost lock stops the push
		cmd = git.NewCommand(held, "receive-pack")
		runCtx = held
	}

	ctx.Resp.Header().Set("Content-Type", fmt.Sprintf("application/x-git-%s-result", service))

	reqBody := ctx.Req.Body

	// Handle GZIP.
	if ctx.Req.Header.Get("Content-Encoding") == "gzip" {
		reqBody, err = gzip.NewReader(reqBody)
		if err != nil {
			log.Error("Fail to create gzip reader: %v", err)
			ctx.Resp.WriteHeader(http.StatusInternalServerError)
			return
		}
	}

	// set this for allow pre-receive and post-receive execute
	h.environ = append(h.environ, "SSH_ORIGINAL_COMMAND="+service)

	if protocol := ctx.Req.Header.Get("Git-Protocol"); protocol != "" && safeGitProtocolHeader.MatchString(protocol) {
		h.environ = append(h.environ, "GIT_PROTOCOL="+protocol)
	}

	var stderr bytes.Buffer
	var stdout io.Writer = ctx.Resp
	counter := &countingWriter{w: ctx.Resp}
	if service == "upload-pack" {
		stdout = counter // only the git command's output is wrapped, never the response writer in middleware
	}
	if inPod {
		err := gitpod.Run(runCtx, h.repo.StorageShare, h.getStorageFolder(), service, false, h.environ, reqBody, stdout)
		if errors.Is(err, gitpod.ErrUnavailable) && counter.n == 0 {
			refuseGitPod(ctx, service)
		} else if err != nil && ctx.Err() == nil {
			log.Error("Fail to serve RPC(%s) in the Git pod of %s: %v", service, h.repo.StorageShare, err)
		}
		if service == "upload-pack" {
			common.RecordGitRead(ctx, h.repo, service, "http", counter.n, h.isWiki, err != nil)
		}
		return
	}
	env := append(os.Environ(), h.environ...)
	if service == "upload-pack" {
		env = git.PackCacheEnv(env)
	}
	cmd.AddArguments("--stateless-rpc")
	if service == "upload-pack" && setting.Git.Timeout.Clone > 0 {
		// ends a transfer idle for this long (protocol v0/v1; v2 has no timeout)
		cmd.AddOptionFormat("--timeout=%d", setting.Git.Timeout.Clone)
	}
	cmd.AddDynamicArguments(h.getRepoDir())
	cmd.SetDescription(fmt.Sprintf("%s %s %s [repo_path: %s]", git.GitExecutable, service, "--stateless-rpc", h.getRepoDir()))
	if err := cmd.Run(&git.RunOpts{
		Dir:               h.getRepoDir(),
		Env:               env,
		Stdout:            stdout,
		Stdin:             reqBody,
		Stderr:            &stderr,
		UseContextTimeout: true,
	}); err != nil {
		if !git.IsErrCanceledOrKilled(err) {
			log.Error("Fail to serve RPC(%s) in %s: %v - %s", service, h.getRepoDir(), err, stderr.String())
		}
		if service == "upload-pack" {
			common.RecordGitRead(ctx, h.repo, service, "http", counter.n, h.isWiki, true)
		}
		return
	}
	if service == "upload-pack" {
		common.RecordGitRead(ctx, h.repo, service, "http", counter.n, h.isWiki, false)
	}
}

// acquireGitOperation takes a git operation slot (git.AcquireOperation) and returns its release function, or answers
// 503 with Retry-After and returns nil when the server is busy (or nil without an answer when the request ended).
func acquireGitOperation(ctx *context.Context) func() {
	release, err := git.AcquireOperation(ctx, gitOperationHolder(ctx))
	if err != nil {
		if errors.Is(err, git.ErrServerBusy) {
			refuseBusy(ctx)
		}
		return nil
	}
	return release
}

// gitOperationHolder names who holds a git operation slot: the Actions task, the signed-in user, else the client IP.
func gitOperationHolder(ctx *context.Context) string {
	if has, taskID := ctx.Authentication.ActionsTaskID().Get(); has {
		return "task:" + strconv.FormatInt(taskID, 10)
	}
	if ctx.Doer != nil {
		return "user:" + strconv.FormatInt(ctx.Doer.ID, 10)
	}
	return "ip:" + common.ClientIP(ctx.Req).String()
}

// refuseSwitching refuses a push that waited too long for the repository's storage switch, or came while the
// repository is read-only during a move (err, a repo_model.ErrSwitchingStorage).
func refuseSwitching(ctx *context.Context, err error) {
	refusal, _ := errors.AsType[repo_model.ErrSwitchingStorage](err)
	ctx.Resp.Header().Set("Retry-After", strconv.Itoa(refusal.RetryAfter()))
	ctx.PlainText(http.StatusServiceUnavailable, refusal.Error())
}

func refuseBusy(ctx *context.Context) {
	ctx.Resp.Header().Set("Retry-After", strconv.Itoa(git.OperationRetryAfter))
	ctx.PlainText(http.StatusServiceUnavailable, "The server is busy, please try again in a moment.")
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// ServiceUploadPack implements Git Smart HTTP protocol
func ServiceUploadPack(ctx *context.Context) {
	h := httpBase(ctx)
	if h != nil {
		serviceRPC(ctx, h, "upload-pack")
	}
}

// ServiceReceivePack implements Git Smart HTTP protocol
func ServiceReceivePack(ctx *context.Context) {
	h := httpBase(ctx)
	if h != nil {
		serviceRPC(ctx, h, "receive-pack")
	}
}

func getServiceType(ctx *context.Context) string {
	serviceType := ctx.Req.FormValue("service")
	if !strings.HasPrefix(serviceType, "git-") {
		return ""
	}
	return strings.TrimPrefix(serviceType, "git-")
}

func updateServerInfo(ctx gocontext.Context, dir string) []byte {
	out, _, err := git.NewCommand(ctx, "update-server-info").RunStdBytes(&git.RunOpts{Dir: dir})
	if err != nil {
		log.Error(fmt.Sprintf("%v - %s", err, string(out)))
	}
	return out
}

func packetWrite(str string) []byte {
	s := strconv.FormatInt(int64(len(str)+4), 16)
	if len(s)%4 != 0 {
		s = strings.Repeat("0", 4-len(s)%4) + s
	}
	return []byte(s + str)
}

// GetInfoRefs implements Git dumb HTTP
func GetInfoRefs(ctx *context.Context) {
	h := httpBase(ctx)
	if h == nil {
		return
	}
	setHeaderNoCache(ctx)
	service := getServiceType(ctx)
	cmd, err := prepareGitCmdWithAllowedService(ctx, service)
	if err == nil {
		// git shows the text of a refusal only at this step (a refused POST is just "RPC failed; HTTP 503"), so a full
		// server refuses here, and the "server is busy" message reaches the user, e.g. in a CI job log.
		// It doesn't queue (the POST that follows does), so a clone waits only once.
		if git.OperationsFull() {
			refuseBusy(ctx)
			return
		}
		if service == "receive-pack" {
			// wait for a storage switch here, where git shows the refusal, and advertise the refs of the new location
			_, unlock, err := repo_module.LockWrite(ctx, h.repo)
			if err != nil {
				if repo_model.IsErrSwitchingStorage(err) {
					refusal, _ := errors.AsType[repo_model.ErrSwitchingStorage](err)
					ctx.Resp.Header().Set("Retry-After", strconv.Itoa(refusal.RetryAfter()))
					refuseGitPush(ctx, refusal.Error())
				} else if ctx.Err() == nil {
					log.Error("Lock the repository for a push: %v", err)
					ctx.Resp.WriteHeader(http.StatusInternalServerError)
				}
				return
			}
			unlock()
		}
		if protocol := ctx.Req.Header.Get("Git-Protocol"); protocol != "" && safeGitProtocolHeader.MatchString(protocol) {
			h.environ = append(h.environ, "GIT_PROTOCOL="+protocol)
		}
		var refs []byte
		inPod, done, err := h.gitPod(ctx)
		defer done()
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("Git pod of %s: %v", h.repo.StorageShare, err)
				refuseGitPod(ctx, service)
			}
			return
		}
		if inPod {
			var out bytes.Buffer
			err = gitpod.Run(ctx, h.repo.StorageShare, h.getStorageFolder(), service, true, h.environ, nil, &out)
			if errors.Is(err, gitpod.ErrUnavailable) {
				refuseGitPod(ctx, service)
				return
			} else if err != nil {
				log.Error("Advertise refs in the Git pod of %s: %v", h.repo.StorageShare, err)
				ctx.PlainText(http.StatusInternalServerError, "the project's Git server failed")
				return
			}
			refs = out.Bytes()
		} else {
			h.environ = append(os.Environ(), h.environ...)
			refs, _, err = cmd.AddArguments("--stateless-rpc", "--advertise-refs", ".").RunStdBytes(&git.RunOpts{Env: h.environ, Dir: h.getRepoDir()})
			if err != nil {
				log.Error(fmt.Sprintf("%v - %s", err, string(refs)))
			}
		}

		ctx.Resp.Header().Set("Content-Type", fmt.Sprintf("application/x-git-%s-advertisement", service))
		ctx.Resp.WriteHeader(http.StatusOK)
		_, _ = ctx.Resp.Write(packetWrite("# service=git-" + service + "\n"))
		_, _ = ctx.Resp.Write([]byte("0000"))
		_, _ = ctx.Resp.Write(refs)
	} else {
		updateServerInfo(ctx, h.getRepoDir())
		h.sendFile(ctx, "text/plain; charset=utf-8", "info/refs")
	}
}

// GetTextFile implements Git dumb HTTP
func GetTextFile(p string) func(*context.Context) {
	return func(ctx *context.Context) {
		h := httpBase(ctx)
		if h != nil {
			setHeaderNoCache(ctx)
			file := ctx.Params("file")
			if file != "" {
				h.sendFile(ctx, "text/plain", "objects/info/"+file)
			} else {
				h.sendFile(ctx, "text/plain", p)
			}
		}
	}
}

// GetInfoPacks implements Git dumb HTTP
func GetInfoPacks(ctx *context.Context) {
	h := httpBase(ctx)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "text/plain; charset=utf-8", "objects/info/packs")
	}
}

// GetLooseObject implements Git dumb HTTP
func GetLooseObject(ctx *context.Context) {
	h := httpBase(ctx)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "application/x-git-loose-object", fmt.Sprintf("objects/%s/%s",
			ctx.Params("head"), ctx.Params("hash")))
	}
}

// GetPackFile implements Git dumb HTTP
func GetPackFile(ctx *context.Context) {
	h := httpBase(ctx)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "application/x-git-packed-objects", "objects/pack/pack-"+ctx.Params("file")+".pack")
	}
}

// GetIdxFile implements Git dumb HTTP
func GetIdxFile(ctx *context.Context) {
	h := httpBase(ctx)
	if h != nil {
		setHeaderCacheForever(ctx)
		h.sendFile(ctx, "application/x-git-packed-objects-toc", "objects/pack/pack-"+ctx.Params("file")+".idx")
	}
}
