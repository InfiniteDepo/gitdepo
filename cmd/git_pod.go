// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

func cmdGitPod() *cli.Command {
	return &cli.Command{
		Name:        "git-pod",
		Usage:       "Serve git for the repositories of one project share (a project Git pod)",
		Description: "Runs git upload-pack and receive-pack for the main instances, on the share mounted at STORAGE_SHARES_ROOT/<share>, and relays its hooks' internal API calls to [git_pods] MAIN_URL. See docs/git-pods.md.",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "share", Usage: "The project share (p-<project id>...)", Required: true},
			&cli.StringFlag{Name: "listen", Usage: "HTTP address for the main instances", Value: ":3000"},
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
	if !strings.HasPrefix(share, "p-") || !repostorage.ValidShare(share) {
		return fmt.Errorf("--share %q is not a project share", share)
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
		{Handler: gitpod.Handler(share), ReadHeaderTimeout: time.Minute},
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
