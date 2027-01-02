// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/gitblob"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"

	"github.com/dustin/go-humanize"
	"github.com/urfave/cli/v3"
)

func cmdGitPod() *cli.Command {
	return &cli.Command{
		Name:        "git-pod",
		Usage:       "Serve git for the repositories of one share (a Git pod)",
		Description: "Runs git upload-pack and receive-pack for the main instances, on the share mounted at STORAGE_SHARES_ROOT/<share>, and relays its hooks' internal API calls to [git_pods] MAIN_URL. See docs/git-pods.md.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "share", Usage: "The share (p-<project id>..., o-<org id>-direct or u-<user id>)", Required: true},
			&cli.StringFlag{Name: "listen", Usage: "HTTP address for the main instances", Value: ":3000"},
			&cli.BoolFlag{Name: "blob", Usage: "Experimental: the repositories are in blob storage, and the share's directory is a cache on the pod's own disk, emptied at start (docs/git-blob-storage.md)"},
			&cli.StringFlag{Name: "blob-cache-size", Usage: "With --blob: how much of the pod's disk the copies may take; the least recently used are removed first. Leave room for running pushes", Value: "50GiB"},
		},
		Action: runGitPod,
	}
}

func runGitPod(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setupConsoleLogger(log.INFO, false, os.Stderr)
	// The pod's container runs this command directly, not the image's entrypoint: its config file, which git and the
	// hooks can read, is written here from the GITEA__ variables, and the share key is only in this process.
	key := os.Getenv(gitpod.ShareKeyEnv)
	if err := os.Unsetenv(gitpod.ShareKeyEnv); err != nil {
		return err
	}
	if err := writeGitPodConfig(setting.CustomConf, os.Environ()); err != nil {
		return err
	}
	setting.InitWorkPathAndCommonConfig(os.Getenv, setting.ArgWorkPathAndCustomConf{CustomConf: setting.CustomConf})
	setting.GitPods.ShareKey = key
	setting.MustInstalled()

	share := c.String("share")
	if gitpod.ShareKind(share) == "" {
		return fmt.Errorf("--share %q is not a project, organization direct or personal share", share)
	}
	if len(setting.GitPods.ShareKey) < 32 || setting.GitPods.MainURL == "" {
		return fmt.Errorf("a Git pod needs %s (at least 32 characters) and [git_pods] MAIN_URL", gitpod.ShareKeyEnv)
	}
	if setting.GitPods.TokenKey != "" {
		return errors.New("a Git pod must not have [git_pods] TOKEN_KEY: only its share's SHARE_KEY")
	}
	setting.CheckRepoMounts()
	if err := git.InitFull(ctx); err != nil {
		return err
	}
	relay, err := gitpod.HookRelay(share)
	if err != nil {
		return err
	}
	var blobs *gitblob.Store
	if c.Bool("blob") {
		if err := prepareBlobShare(share); err != nil {
			return err
		}
		size, err := humanize.ParseBytes(c.String("blob-cache-size"))
		if err != nil || size == 0 || size > math.MaxInt64 {
			return fmt.Errorf("--blob-cache-size: invalid size %q", c.String("blob-cache-size"))
		}
		blobs = gitblob.NewStore(int64(size))
		mux := http.NewServeMux()
		mux.Handle("/", relay)
		mux.HandleFunc(private.HookBlobCommitRoute, blobs.ServeHook)
		mux.HandleFunc(private.HookBlobPrepareRoute, blobs.ServePrepare)
		relay = mux
	}
	// the hooks refuse to run without the repository root, which a pod has only when its share is mounted inside it
	if err := os.MkdirAll(setting.RepoRootPath, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(setting.InternalListenerPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(setting.InternalListenerPath) // a socket left by an earlier run of this pod
	socket, err := net.Listen("unix", setting.InternalListenerPath)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", c.String("listen"))
	if err != nil {
		return err
	}
	log.Info("Git pod for %s on %s, hooks relayed to %s", share, listener.Addr(), setting.GitPods.MainURL)

	servers := []*http.Server{
		{Handler: gitpod.Handler(share, blobs), ReadHeaderTimeout: time.Minute},
		{Handler: relay, ReadHeaderTimeout: time.Minute},
	}
	errs := make(chan error, 2)
	for i, l := range []net.Listener{listener, socket} {
		go func() { errs <- servers[i].Serve(l) }()
	}
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	// finish the running git requests (the pod's terminationGracePeriodSeconds bounds them); their hooks need the relay
	for _, s := range servers {
		_ = s.Shutdown(context.Background())
	}
	return nil
}

// prepareBlobShare empties the share's directory (a git killed with an earlier run of the pod leaves lock files) and
// installs the hook that stores pushes. A mounted share is refused: it would be emptied.
func prepareBlobShare(share string) error {
	dir := repostorage.SharePath(share)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	marker := filepath.Join(dir, ".blob-cache")
	if _, err := os.Stat(marker); err != nil && len(entries) > 0 {
		return fmt.Errorf("--blob: %s holds files that aren't a cache", dir)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != filepath.Base(marker) {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return git.InstallBlobHook()
}

// writeGitPodConfig writes a Git pod's config file afresh from the GITEA__ variables, as the image's entrypoint
// would, and refuses any key in it: git and the hooks run as the same user and can read the file.
func writeGitPodConfig(file string, environ []string) error {
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // an earlier start of the container on the same emptyDir
	}
	cfg, err := setting.NewConfigProviderFromFile(file)
	if err != nil {
		return err
	}
	setting.EnvironmentToConfig(cfg, environ)
	if sec := cfg.Section("git_pods"); sec.HasKey("TOKEN_KEY") || sec.HasKey("SHARE_KEY") {
		return errors.New("a Git pod's config must hold no [git_pods] TOKEN_KEY or SHARE_KEY")
	}
	return cfg.Save()
}
