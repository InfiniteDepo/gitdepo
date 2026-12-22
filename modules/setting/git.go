// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/log"
)

// Git settings
var Git = struct {
	Path                 string
	HomePath             string
	DisableDiffHighlight bool

	MaxGitDiffLines          int
	MaxGitDiffLineCharacters int
	CommitsRangeSize         int // CommitsRangeSize the default commits range size
	BranchesRangeSize        int // BranchesRangeSize the default branches range size
	VerbosePush              bool
	VerbosePushDelay         time.Duration
	GCArgs                   []string `ini:"GC_ARGS" delim:" "`
	PullRequestPushMessage   bool
	DisablePartialClone      bool
	MaxConcurrentOperations  int           `ini:"-"` // clone, fetch and push requests served at once over HTTP and SSH, 0 = no limit
	OperationQueueTimeout    time.Duration `ini:"-"` // how long a request over the limit waits for a free slot before it is refused
	Timeout                  struct {
		Default int
		Migrate int
		Mirror  int
		Clone   int
		Pull    int
		GC      int `ini:"GC"`
		Grep    int
	} `ini:"git.timeout"`
}{
	DisableDiffHighlight:     false,
	MaxGitDiffLines:          1000,
	MaxGitDiffLineCharacters: 5000,
	CommitsRangeSize:         50,
	BranchesRangeSize:        20,
	VerbosePush:              true,
	VerbosePushDelay:         5 * time.Second,
	GCArgs:                   []string{},
	PullRequestPushMessage:   true,
	DisablePartialClone:      false,
	OperationQueueTimeout:    time.Minute,
	Timeout: struct {
		Default int
		Migrate int
		Mirror  int
		Clone   int
		Pull    int
		GC      int `ini:"GC"`
		Grep    int
	}{
		Default: 360,
		Migrate: 600,
		Mirror:  300,
		Clone:   300,
		Pull:    300,
		GC:      60,
		Grep:    2,
	},
}

// GitCache is [git.cache], the local disk cache of the packs built for clones and fetches (modules/git/packcache).
var GitCache = struct {
	Enabled bool
	Path    string
	MaxSize int64
	MaxAge  time.Duration
}{}

type GitConfigType struct {
	Options map[string]string // git config key is case-insensitive, always use lower-case
}

func (c *GitConfigType) SetOption(key, val string) {
	c.Options[strings.ToLower(key)] = val
}

func (c *GitConfigType) GetOption(key string) string {
	return c.Options[strings.ToLower(key)]
}

var GitConfig = GitConfigType{
	Options: make(map[string]string),
}

func loadGitFrom(rootCfg ConfigProvider) {
	sec := rootCfg.Section("git")
	deprecatedSettingWarning(rootCfg, "git", "MAX_GIT_DIFF_FILES", "ui", "DIFF_PAGING_NUM")
	if err := sec.MapTo(&Git); err != nil {
		log.Fatal("Failed to map Git settings: %v", err)
	}

	secGitConfig := rootCfg.Section("git.config")
	GitConfig.Options = make(map[string]string)
	GitConfig.SetOption("diff.algorithm", "histogram")
	GitConfig.SetOption("core.logAllRefUpdates", "true")
	GitConfig.SetOption("gc.reflogExpire", "90")

	GitConfig.SetOption("transfer.fsckObjects", "true")
	// To ignore specific warnings they have to be set for all of the three
	// scenarios. Per git-config(1): "To uniformly configure the same fsck
	// settings in different circumstances, all three of them must be set to the
	// same values."
	for _, prefix := range []string{"fsck.", "fetch.fsck.", "receive.fsck."} {
		GitConfig.SetOption(prefix+"badTimezone", "ignore")
		GitConfig.SetOption(prefix+"missingSpaceBeforeDate", "ignore")
		GitConfig.SetOption(prefix+"zeroPaddedFilemode", "ignore")
	}

	for _, key := range secGitConfig.Keys() {
		GitConfig.SetOption(key.Name(), key.String())
	}

	loadGitOperationLimit(sec)

	secCache := rootCfg.Section("git.cache")
	GitCache.Enabled = secCache.Key("ENABLED").MustBool(false)
	GitCache.Path = secCache.Key("PATH").MustString("git-cache")
	if !filepath.IsAbs(GitCache.Path) {
		GitCache.Path = filepath.Join(AppDataPath, GitCache.Path)
	}
	GitCache.Path = filepath.Clean(GitCache.Path)
	secCache.Key("MAX_SIZE").MustString("10 GiB")
	if GitCache.MaxSize = mustBytes(secCache, "MAX_SIZE"); GitCache.MaxSize < 0 {
		log.Fatal("[git.cache] MAX_SIZE is not a valid size: %q", secCache.Key("MAX_SIZE").String())
	}
	var err error
	if GitCache.MaxAge, err = secCache.Key("MAX_AGE").MustDuration(24 * time.Hour); err != nil {
		log.Fatal("[git.cache] MAX_AGE is not a valid duration: %v", err)
	}
	if GitCache.Enabled && !packcache.Supported {
		log.Warn("[git.cache] is not supported on this system and stays off")
		GitCache.Enabled = false
	}

	Git.HomePath = sec.Key("HOME_PATH").MustString("home")
	if !filepath.IsAbs(Git.HomePath) {
		Git.HomePath = filepath.Join(AppDataPath, Git.HomePath)
	} else {
		Git.HomePath = filepath.Clean(Git.HomePath)
	}
}

// loadGitOperationLimit reads MAX_CONCURRENT_OPERATIONS (default 4 per usable CPU, negative = 0 = no limit) and
// OPERATION_QUEUE_TIMEOUT (a duration, or a bare number of seconds; at least one second).
func loadGitOperationLimit(sec ConfigSection) {
	Git.MaxConcurrentOperations = sec.Key("MAX_CONCURRENT_OPERATIONS").MustInt(4 * runtime.GOMAXPROCS(0))
	if Git.MaxConcurrentOperations < 0 {
		log.Warn("[git] MAX_CONCURRENT_OPERATIONS = %d is negative, the limit is off", Git.MaxConcurrentOperations)
		Git.MaxConcurrentOperations = 0
	}

	Git.OperationQueueTimeout = time.Minute
	if raw := strings.TrimSpace(sec.Key("OPERATION_QUEUE_TIMEOUT").String()); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			Git.OperationQueueTimeout = time.Duration(n) * time.Second
		} else if d, err := time.ParseDuration(raw); err == nil {
			Git.OperationQueueTimeout = d
		} else {
			log.Warn("[git] OPERATION_QUEUE_TIMEOUT = %q is not a duration, using %s", raw, Git.OperationQueueTimeout)
		}
	}
	if Git.OperationQueueTimeout < time.Second {
		log.Warn("[git] OPERATION_QUEUE_TIMEOUT = %s is below one second, using 1s", Git.OperationQueueTimeout)
		Git.OperationQueueTimeout = time.Second
	}
}
