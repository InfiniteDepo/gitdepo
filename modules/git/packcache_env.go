// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"strconv"
	"sync"

	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

// PackCacheEnv adds to envs, the environment of an upload-pack gitdepo serves after its permission check, the
// pack-objects hook of the pack cache ([git.cache], modules/git/packcache). git reads uploadpack.packObjectsHook only
// from protected config (system, global, command line or environment), never from a repository's config, so this
// is the only way to reach the hook.
func PackCacheEnv(envs []string) []string {
	if !setting.GitCache.Enabled {
		return envs
	}
	// git appends `git pack-objects <args>` and runs it with the shell
	hook := util.ShellEscape(packCacheHookBinary()) + " hook pack-objects" +
		" --dir=" + util.ShellEscape(setting.GitCache.Path) +
		" --max-size=" + strconv.FormatInt(setting.GitCache.MaxSize, 10) +
		" --max-age=" + setting.GitCache.MaxAge.String() +
		" --git=" + util.ShellEscape(GitExecutable) + " --"
	return appendConfigEnv(envs, "uploadpack.packObjectsHook", hook)
}

// packCacheHookBinary checks the hook binary once per process: serv starts one per SSH request.
var packCacheHookBinary = sync.OnceValue(hookBinaryPath)

// PackCacheOptions are the pack cache's settings.
func PackCacheOptions() packcache.Options {
	return packcache.Options{Dir: setting.GitCache.Path, MaxSize: setting.GitCache.MaxSize, MaxAge: setting.GitCache.MaxAge, Git: GitExecutable}
}
