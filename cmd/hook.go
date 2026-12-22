// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import "forgejo.org/cmd/hook"

// The hook command and the CLI helpers it shares with the other commands are in cmd/hook, which the lean hook binary
// (cmd/gitdepo-hook) links without the rest of the server.
var (
	setup                       = hook.Setup
	fail                        = hook.Fail
	installSignals              = hook.InstallSignals
	setupConsoleLogger          = hook.SetupConsoleLogger
	PrepareConsoleLoggerLevel   = hook.PrepareConsoleLoggerLevel
	cmdHelp                     = hook.Help
	appGlobalFlags              = hook.AppGlobalFlags
	prepareSubcommandWithConfig = hook.PrepareSubcommandWithConfig
)
