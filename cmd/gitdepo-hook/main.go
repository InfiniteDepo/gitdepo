// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// gitdepo-hook runs the git hooks (`gitdepo-hook hook --config=... pre-receive`). It is installed next to the main
// binary as <main binary>-hook and links only the config, logging and internal API client: the main binary spends most
// of a hook's CPU time initialising packages a hook never uses.
package main

import (
	"os"
	"time"

	"forgejo.org/cmd/hook"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

var (
	Version        = "development" // set by the Makefile, as for the main binary
	ForgejoVersion = "1.0.0"
)

func main() {
	setting.AppVer = Version
	setting.ForgejoVersion = ForgejoVersion
	setting.AppStartTime = time.Now().UTC()
	hook.ForgejoEnv()
	cli.OsExiter = func(code int) {
		log.GetManager().Close()
		os.Exit(code)
	}
	_ = hook.RunApp(hook.NewApp(Version), os.Args...) // RunApp has handled the error
	log.GetManager().Close()
}
