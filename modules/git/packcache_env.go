// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"os"
	"path/filepath"
	"strconv"

	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

// PackCacheEnv adds to envs, the environment of an upload-pack gitdepo serves after its permission check, the
// pack-objects hook of the pack cache ([git.cache], modules/git/packcache). git reads uploadpack.packObjectsHook only
// from protected config (system, global, command line or environment), never from a repository's config, so this
// is the only way to reach the hook. Before the server has written the hook script (InitDelegateHooks), it adds none.
func PackCacheEnv(envs []string) []string {
	if !setting.GitCache.Enabled {
		return envs
	}
	script := filepath.Join(HomeDir(), "hooks", packObjectsHookScript)
	if _, err := os.Stat(script); err != nil {
		return envs
	}
	// git appends `git pack-objects <args>` and runs it with the shell
	hook := util.ShellEscape(script) +
		" --dir=" + util.ShellEscape(setting.GitCache.Path) +
		" --max-size=" + strconv.FormatInt(setting.GitCache.MaxSize, 10) +
		" --max-age=" + setting.GitCache.MaxAge.String() +
		" --git=" + util.ShellEscape(GitExecutable) + " --"
	return appendConfigEnv(envs, "uploadpack.packObjectsHook", hook)
}

// PackCacheOptions are the pack cache's settings.
func PackCacheOptions() packcache.Options {
	return packcache.Options{Dir: setting.GitCache.Path, MaxSize: setting.GitCache.MaxSize, MaxAge: setting.GitCache.MaxAge, Git: GitExecutable}
}

// PurgePackCache removes a repository's cached packs on this node: it was deleted, or its directory moved.
func PurgePackCache(repoID int64) {
	if !setting.GitCache.Enabled {
		return
	}
	if err := packcache.PurgeRepo(PackCacheOptions(), repoID); err != nil {
		log.Warn("Unable to purge the pack cache of repository %d: %v", repoID, err)
	}
}
