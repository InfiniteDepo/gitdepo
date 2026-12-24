// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"forgejo.org/modules/log"
)

// Layouts of new repositories on disk (see docs/storage-layout.md).
const (
	// RepoStorageLegacy puts a repository at <ROOT>/<owner>/[<project>/]<name>.git; its directories follow renames.
	RepoStorageLegacy = "legacy"
	// RepoStorageByID puts a repository at <share>/<id>.git, the share per project (p-<id>), per organization for its
	// repositories outside projects (o-<id>-direct) or per user (u-<id>); renames never move it.
	RepoStorageByID = "by-id"
)

// RepoStorage is where repositories are stored: the layout only decides where a new repository goes, every
// repository keeps the location recorded for it.
var RepoStorage = struct {
	Layout     string
	Provider   string // of the shares; only "local" (directories under SharesRoot)
	SharesRoot string // "" = <ROOT>/.shares, read through RepoSharesRoot
	// MoveLockTimeout is how long a change of git data waits for a repository's storage switch before it is refused.
	MoveLockTimeout time.Duration
	// MoveRetention is how long the old copy of a moved repository is kept, read-only, for a rollback.
	MoveRetention time.Duration
	// ProjectMoveConcurrency is how many repositories of projects moved to another organization are copied at once.
	ProjectMoveConcurrency int
	// ProjectMoveBandwidth roughly caps those copies in bytes per second, averaged over an hour; 0 = no cap.
	ProjectMoveBandwidth int64
	// MountCheck is what the server does at start when a repository mount lacks the NFS options git needs:
	// MountCheckRefuse or MountCheckWarn (CheckRepoMounts).
	MountCheck string
}{
	Layout:          RepoStorageLegacy,
	Provider:        "local",
	MoveLockTimeout: time.Minute,
	MoveRetention:   7 * 24 * time.Hour,
	MountCheck:      MountCheckRefuse,

	ProjectMoveConcurrency: 2,
}

func loadRepoStorageFrom(rootCfg ConfigProvider) {
	sec := rootCfg.Section("repository")
	RepoStorage.Layout = sec.Key("STORAGE_LAYOUT").MustString(RepoStorageLegacy)
	if RepoStorage.Layout != RepoStorageLegacy && RepoStorage.Layout != RepoStorageByID {
		log.Fatal("Invalid [repository] STORAGE_LAYOUT %q: must be %s or %s", RepoStorage.Layout, RepoStorageLegacy, RepoStorageByID)
	}
	RepoStorage.Provider = sec.Key("STORAGE_PROVIDER").MustString("local")
	if RepoStorage.Provider != "local" {
		log.Fatal("Invalid [repository] STORAGE_PROVIDER %q: only local is supported", RepoStorage.Provider)
	}
	var errTimeout, errRetention error
	RepoStorage.MoveLockTimeout, errTimeout = sec.Key("STORAGE_MOVE_LOCK_TIMEOUT").MustDuration(time.Minute)
	RepoStorage.MoveRetention, errRetention = sec.Key("STORAGE_MOVE_RETENTION").MustDuration(7 * 24 * time.Hour)
	if errTimeout != nil || errRetention != nil || RepoStorage.MoveLockTimeout <= 0 || RepoStorage.MoveRetention < 0 {
		log.Fatal("Invalid [repository] STORAGE_MOVE_LOCK_TIMEOUT or STORAGE_MOVE_RETENTION: the timeout must be positive, the retention not negative")
	}
	RepoStorage.MountCheck = sec.Key("STORAGE_MOUNT_CHECK").MustString(MountCheckRefuse)
	if RepoStorage.MountCheck != MountCheckRefuse && RepoStorage.MountCheck != MountCheckWarn {
		log.Fatal("Invalid [repository] STORAGE_MOUNT_CHECK %q: must be %s or %s", RepoStorage.MountCheck, MountCheckRefuse, MountCheckWarn)
	}
	RepoStorage.ProjectMoveConcurrency = sec.Key("STORAGE_PROJECT_MOVE_CONCURRENCY").MustInt(2)
	if RepoStorage.ProjectMoveConcurrency < 1 {
		log.Fatal("Invalid [repository] STORAGE_PROJECT_MOVE_CONCURRENCY: must be at least 1")
	}
	RepoStorage.ProjectMoveBandwidth = 0
	if sec.Key("STORAGE_PROJECT_MOVE_BANDWIDTH").String() != "" {
		if RepoStorage.ProjectMoveBandwidth = mustBytes(sec, "STORAGE_PROJECT_MOVE_BANDWIDTH"); RepoStorage.ProjectMoveBandwidth < 0 {
			log.Fatal("Invalid [repository] STORAGE_PROJECT_MOVE_BANDWIDTH: must be a size in bytes per second, e.g. 50MB")
		}
	}
	RepoStorage.SharesRoot = sec.Key("STORAGE_SHARES_ROOT").String()
	if RepoStorage.SharesRoot != "" {
		if !filepath.IsAbs(RepoStorage.SharesRoot) {
			RepoStorage.SharesRoot = filepath.Join(AppWorkPath, RepoStorage.SharesRoot)
		}
		RepoStorage.SharesRoot = filepath.Clean(RepoStorage.SharesRoot)
		if err := checkSharesRoot(RepoStorage.SharesRoot, RepoRootPath); err != nil {
			log.Fatal("Invalid [repository] STORAGE_SHARES_ROOT: %v", err)
		}
	}
}

// checkSharesRoot refuses a shares root that is the repository root or inside it where a user or organization
// directory can be (a first path part not starting with "."): renaming or deleting that owner would move or remove
// every share.
func checkSharesRoot(sharesRoot, repoRoot string) error {
	rel, err := filepath.Rel(filepath.Clean(repoRoot), sharesRoot)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil // outside the repository root
	}
	if rel == "." {
		return fmt.Errorf("%s is the repository root", sharesRoot)
	}
	if first, _, _ := strings.Cut(rel, string(filepath.Separator)); !strings.HasPrefix(first, ".") {
		return fmt.Errorf("%s is inside the repository root under %q, a name an owner can take; use a directory starting with \".\" or one outside %s", sharesRoot, first, repoRoot)
	}
	return nil
}

// RepoSharesRoot is the directory of the local provider's shares. The default is inside the repository root, in a
// directory no user name can take (names start with a letter or digit), so it is on the same volume and in dumps.
func RepoSharesRoot() string {
	if RepoStorage.SharesRoot != "" {
		return RepoStorage.SharesRoot
	}
	return filepath.Join(RepoRootPath, ".shares")
}
