// Copyright 2016 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package routers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"runtime"

	"forgejo.org/models"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/eventsource"
	"forgejo.org/modules/git"
	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/highlight"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/log"
	"forgejo.org/modules/markup"
	"forgejo.org/modules/markup/external"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/ssh"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/svg"
	"forgejo.org/modules/system"
	"forgejo.org/modules/templates"
	"forgejo.org/modules/translation"
	"forgejo.org/modules/web"
	actions_router "forgejo.org/routers/api/actions"
	forgejo "forgejo.org/routers/api/forgejo/v1"
	"forgejo.org/routers/api/mcp"
	packages_router "forgejo.org/routers/api/packages"
	apiv1 "forgejo.org/routers/api/v1"
	"forgejo.org/routers/common"
	"forgejo.org/routers/private"
	web_routers "forgejo.org/routers/web"
	actions_service "forgejo.org/services/actions"
	audit_service "forgejo.org/services/audit"
	auth_method "forgejo.org/services/auth/method"
	"forgejo.org/services/auth/source/oauth2"
	"forgejo.org/services/authz"
	"forgejo.org/services/automerge"
	app_context "forgejo.org/services/context"
	"forgejo.org/services/cron"
	dependency_service "forgejo.org/services/dependency"
	federation_service "forgejo.org/services/federation"
	feed_service "forgejo.org/services/feed"
	"forgejo.org/services/gitpods"
	indexer_service "forgejo.org/services/indexer"
	"forgejo.org/services/mailer"
	mailer_incoming "forgejo.org/services/mailer/incoming"
	markup_service "forgejo.org/services/markup"
	"forgejo.org/services/mergeforward"
	"forgejo.org/services/mergequeue"
	migrations_allowlist "forgejo.org/services/migrations/allowlist"
	mirror_service "forgejo.org/services/mirror"
	pull_service "forgejo.org/services/pull"
	release_service "forgejo.org/services/release"
	"forgejo.org/services/repobundle"
	"forgejo.org/services/repomove"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/services/repository/archiver"
	secretscan_service "forgejo.org/services/secretscan"
	"forgejo.org/services/stats"
	"forgejo.org/services/task"
	"forgejo.org/services/uinotification"
	vulnerability_service "forgejo.org/services/vulnerability"
	"forgejo.org/services/webhook"
)

func mustInit(fn func() error) {
	err := fn()
	if err != nil {
		ptr := reflect.ValueOf(fn).Pointer()
		fi := runtime.FuncForPC(ptr)
		log.Fatal("%s failed: %v", fi.Name(), err)
	}
}

func mustInitCtx(ctx context.Context, fn func(ctx context.Context) error) {
	err := fn(ctx)
	if err != nil {
		ptr := reflect.ValueOf(fn).Pointer()
		fi := runtime.FuncForPC(ptr)
		log.Fatal("%s(ctx) failed: %v", fi.Name(), err)
	}
}

func syncAppConfForGit(ctx context.Context) error {
	runtimeState := new(system.RuntimeState)
	if err := system.AppState.Get(ctx, runtimeState); err != nil {
		return err
	}

	updated := false
	if runtimeState.LastAppPath != setting.AppPath {
		log.Info("AppPath changed from '%s' to '%s'", runtimeState.LastAppPath, setting.AppPath)
		runtimeState.LastAppPath = setting.AppPath
		updated = true
	}
	if runtimeState.LastCustomConf != setting.CustomConf {
		log.Info("CustomConf changed from '%s' to '%s'", runtimeState.LastCustomConf, setting.CustomConf)
		runtimeState.LastCustomConf = setting.CustomConf
		updated = true
	}

	if updated {
		return system.AppState.Set(ctx, runtimeState)
	}
	return nil
}

func InitWebInstallPage(ctx context.Context) {
	translation.InitLocales(ctx)
	setting.LoadSettingsForInstall()
	mustInit(svg.Init)
}

// InitWebInstalled is for global installed configuration.
func InitWebInstalled(ctx context.Context) {
	mustInitCtx(ctx, git.InitFull)
	log.Info("Git version: %s (home: %s)", git.VersionInfo(), git.HomeDir())
	if setting.GitCache.Enabled {
		// files of builds a crash or restart cut short, expired entries, and the size limit while no request comes
		go graceful.GetManager().RunWithShutdownContext(func(ctx context.Context) {
			packcache.RunEvictions(ctx, git.PackCacheOptions())
		})
	}

	// Setup i18n
	translation.InitLocales(ctx)

	setting.LoadSettings()
	setting.CheckSharedBackends()
	setting.CheckRepoMounts()
	mustInit(storage.Init)

	mailer.NewContext(ctx)
	mustInit(cache.Init)
	mustInit(feed_service.Init)
	mustInit(federation_service.Init)
	mustInit(uinotification.Init)
	mustInitCtx(ctx, archiver.Init)

	highlight.NewContext()
	external.RegisterRenderers()
	markup.Init(markup_service.ProcessorHelper())

	if setting.EnableSQLite3 {
		log.Info("SQLite3 support is enabled")
	} else if setting.Database.Type.IsSQLite3() {
		log.Fatal("SQLite3 support is disabled, but it is used for database setting. Please get or build a Forgejo release with SQLite3 support.")
	}

	mustInitCtx(ctx, common.InitDBEngine)
	log.Info("ORM engine initialization successful!")
	mustInit(system.Init)
	mustInitCtx(ctx, oauth2.Init)

	mustInit(release_service.Init)

	mustInitCtx(ctx, models.Init)
	mustInitCtx(ctx, warnReservedNamesInUse)
	mustInitCtx(ctx, auth_model.Init)
	mustInit(authz.CheckScopePolicy)
	mustInitCtx(ctx, repo_service.Init)

	// Booting long running goroutines.
	mustInit(indexer_service.Init)

	mirror_service.InitSyncMirrors()
	mustInit(webhook.Init)
	mustInit(pull_service.Init)
	mustInit(automerge.Init)
	mustInit(mergequeue.Init)
	mustInit(mergeforward.Init)
	mustInitCtx(ctx, repomove.Init)
	mustInitCtx(ctx, gitpods.Init)
	mustInit(dependency_service.Init)
	mustInit(secretscan_service.Init)
	app_context.SecretScanningEnabled = secretscan_service.Enabled
	mustInit(vulnerability_service.Init)
	mustInit(repobundle.Init)
	mustInit(task.Init)
	mustInit(migrations_allowlist.Init)
	eventsource.GetManager().Init()
	mustInitCtx(ctx, mailer_incoming.Init)

	mustInitCtx(ctx, syncAppConfForGit)

	mustInitCtx(ctx, ssh.Init)

	auth_method.Init()
	mustInit(svg.Init)

	actions_service.Init()
	mustInit(stats.Init)

	mustInit(actions_router.InitOIDC)

	mustInitCtx(ctx, RecordInstanceStarted)
	go graceful.GetManager().RunWithShutdownContext(audit_model.RunAggregator)
	if !setting.IsInTesting { // the tests seal by hand, or their row counts and query counts would flake
		go graceful.GetManager().RunWithShutdownContext(audit_service.RunSealer)
	}

	// Finally start up the cron
	cron.NewContext(ctx)
}

// RecordInstanceStarted records the start of the web server with the version and the SHA-256 of app.ini, so that
// changes to app.ini leave a trace in the audit log.
func RecordInstanceStarted(ctx context.Context) error {
	conf, err := os.ReadFile(setting.CustomConf)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	sum := sha256.Sum256(conf)
	return audit_model.Record(audit_model.WithSystem(ctx, "instance"), audit_model.Event{
		Action:     "audit.instance.started",
		Result:     audit_model.ResultSuccess,
		TargetType: "instance",
		Data:       map[string]any{"version": setting.AppVer, "config_sha256": hex.EncodeToString(sum[:])},
	})
}

// NormalRoutes represents non install routes
func NormalRoutes() *web.Route {
	_ = templates.HTMLRenderer()
	r := web.NewRoute()
	r.Use(common.ProtocolMiddlewares()...)

	r.Mount("/", web_routers.Routes())
	api := apiv1.Routes()
	r.Mount("/api/v1", api)
	r.Any("/api/mcp", mcp.Handlers(api)...)
	r.Mount("/api/forgejo/v1", forgejo.Routes())
	r.Mount("/rest", apiv1.BitbucketRoutes())

	r.Post("/-/fetch-redirect", common.FetchRedirectDelegate)

	r.Mount(gitpod.RelayPrefix, private.GitPodRelayRoutes())
	if setting.Indexer.RepoIndexerEnabled && setting.Indexer.RepoSearchPod {
		// requests of the instances that send code search here, signed (see docs/code-search.md)
		r.Post("/api/code_search/{action}", code_indexer.ServePod)
	}
	if setting.Indexer.RepoIndexerEnabled && len(setting.Indexer.RepoSearchPods) > 0 {
		// the search pods read the repositories through these instances, signed (see docs/code-search.md)
		r.Post("/api/code_search/content/{action}", code_indexer.ContentHandler().ServeHTTP)
	}

	if setting.Packages.Enabled {
		// This implements package support for most package managers
		r.Mount("/api/packages", packages_router.CommonRoutes())
		// This implements the OCI API (Note this is not preceded by /api but is instead /v2)
		r.Mount("/v2", packages_router.ContainerRoutes())
	}

	if setting.Actions.Enabled {
		prefix := "/api/actions"
		r.Mount(prefix, actions_router.Routes(prefix))

		// TODO: Pipeline api used for runner internal communication with gitea server. but only artifact is used for now.
		// In Github, it uses ACTIONS_RUNTIME_URL=https://pipelines.actions.githubusercontent.com/fLgcSHkPGySXeIFrg8W8OBSfeg3b5Fls1A1CwX566g8PayEGlg/
		// TODO: this prefix should be generated with a token string with runner ?
		prefix = "/api/actions_pipeline"
		r.Mount(prefix, actions_router.ArtifactsRoutes(prefix))
		prefix = actions_router.ArtifactV4RouteBase
		r.Mount(prefix, actions_router.ArtifactsV4Routes(prefix))
	}

	return r
}

func InternalRoutes() *web.Route {
	r := web.NewRoute()
	r.Use(common.ProtocolMiddlewares()...)
	r.Mount("/api/internal/", private.Routes())
	return r
}

// warnReservedNamesInUse warns about accounts whose name has become a reserved top-level path since they were created
// (e.g. "scm", now Bitbucket's clone paths), so their web, git and LFS paths are served by something else.
func warnReservedNamesInUse(ctx context.Context) error {
	names, err := user_model.ReservedNamesInUse(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		log.Warn("The account %q has a reserved name: some of its paths, e.g. git and LFS over HTTP of its repositories in projects, are served by something else. Rename it.", name)
	}
	return nil
}
