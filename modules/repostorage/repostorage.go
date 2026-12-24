// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package repostorage resolves where a repository's git data lives: a share (a volume) and a folder in it, as
// recorded per repository. See docs/storage-layout.md.
package repostorage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"forgejo.org/modules/setting"
)

// LegacyShare is the repository root itself: legacy repositories are at <owner>/[<project>/]<name>.git in it.
const LegacyShare = ""

// Provider creates and measures the shares repositories live on. The legacy share is not the provider's: it is
// always the repository root. Every share is at SharePath, whatever the provider: a directory, or where the share is
// mounted.
type Provider interface {
	// CreateShare makes a share ready for repositories; creating one that exists is no error. A provider that
	// prepares the share in the background returns ErrShareNotReady until it is ready.
	CreateShare(ctx context.Context, share string) error
	// Usage returns the bytes the share holds.
	Usage(ctx context.Context, share string) (int64, error)
}

// Snapshot is a point-in-time copy of a whole share, taken by its provider.
type Snapshot struct {
	// ID is the provider's name for the snapshot (Azure: its snapshot time as Azure writes it).
	ID      string
	Created time.Time
}

// Snapshotter is a provider that takes snapshots of its shares (Azure Files share snapshots). The local provider
// takes none: projects there are backed up by their repositories' bundles (see docs/backups.md).
type Snapshotter interface {
	CreateSnapshot(ctx context.Context, share string) (Snapshot, error)
	// ListSnapshots returns every snapshot of the share, also ones gitdepo didn't take.
	ListSnapshots(ctx context.Context, share string) ([]Snapshot, error)
	// DeleteSnapshot deletes one snapshot; a snapshot that is gone already is no error.
	DeleteSnapshot(ctx context.Context, share, id string) error
	// SnapshotPath is the directory where the files of a snapshot are read, on the share's mount.
	SnapshotPath(share, id string) string
}

// GetSnapshotter returns the configured provider when it takes snapshots, else nil. A variable so tests can set one.
var GetSnapshotter = func() Snapshotter {
	s, _ := GetProvider().(Snapshotter)
	return s
}

// ShareNotReadyMessage is what a change answers when its share is still being prepared: web pages, the API (503 with
// Retry-After) and git's own output.
const ShareNotReadyMessage = "Storage for this repository is being prepared, try again in a minute"

// ShareNotReadyRetryAfter is the Retry-After, in seconds, of a refusal with ShareNotReadyMessage.
const ShareNotReadyRetryAfter = 30

// ErrShareNotReady is a share its provider is still preparing (a new Azure storage account takes minutes).
type ErrShareNotReady struct {
	Share string
}

func (err ErrShareNotReady) Error() string {
	return ShareNotReadyMessage
}

// IsErrShareNotReady reports whether err is or wraps an ErrShareNotReady.
func IsErrShareNotReady(err error) bool {
	return errors.As(err, &ErrShareNotReady{})
}

var providers = map[string]Provider{"local": localProvider{}}

// RegisterProvider makes a provider available under the name [repository] STORAGE_PROVIDER takes.
func RegisterProvider(name string, p Provider) {
	providers[name] = p
}

var shareNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidShare reports whether a share name is one gitdepo creates: lowercase letters, digits and dashes.
func ValidShare(share string) bool {
	return share == LegacyShare || shareNamePattern.MatchString(share)
}

// ValidFolder reports whether a folder is a clean relative path to a bare repository, so that it can't point
// outside its share.
func ValidFolder(folder string) bool {
	return !path.IsAbs(folder) && !strings.ContainsRune(folder, '\\') && path.Clean(folder) == folder &&
		!strings.HasPrefix(folder, ".") && strings.HasSuffix(folder, ".git")
}

// GetProvider returns the configured provider.
func GetProvider() Provider {
	if p, ok := providers[setting.RepoStorage.Provider]; ok {
		return p
	}
	return missingProvider(setting.RepoStorage.Provider)
}

// SharePath returns the directory of a share: <shares root>/<share>.
func SharePath(share string) string {
	return filepath.Join(setting.RepoSharesRoot(), share)
}

// ProjectShareFollowsOwner reports whether a project moved to another organization must move to a new share: a
// provider that places shares by their owner (e.g. one storage account per organization) answers yes by having a
// ProjectShareFollowsOwner() bool method. The local provider keeps every share under one root, so a moved project
// keeps its share. A variable so tests can change the answer.
var ProjectShareFollowsOwner = func() bool {
	p, ok := GetProvider().(interface{ ProjectShareFollowsOwner() bool })
	return ok && p.ProjectShareFollowsOwner()
}

// Path returns the directory of a folder on a share.
func Path(share, folder string) string {
	root := setting.RepoRootPath
	if share != LegacyShare {
		root = SharePath(share)
	}
	return filepath.Join(root, filepath.FromSlash(folder))
}

// CheckedPath is Path for a location that didn't come from this process's database, such as one an internal API
// call returned: an invalid share or folder is an error.
func CheckedPath(share, folder string) (string, error) {
	if !ValidShare(share) || !ValidFolder(folder) {
		return "", fmt.Errorf("invalid storage location %q %q", share, folder)
	}
	return Path(share, folder), nil
}

// InvalidPath is the path of an invalid location: a directory gitdepo never creates, under the shares root.
func InvalidPath() string {
	return filepath.Join(setting.RepoSharesRoot(), ".invalid-location", "invalid.git")
}

// WikiPath returns the wiki directory that goes with a repository directory: <name>.git has <name>.wiki.git.
func WikiPath(repoPath string) string {
	return strings.TrimSuffix(repoPath, ".git") + ".wiki.git"
}

// localProvider keeps every share as a directory under setting.RepoSharesRoot(), e.g. on a ReadWriteMany volume.
type localProvider struct{}

func (localProvider) CreateShare(_ context.Context, share string) error {
	if share == LegacyShare || !ValidShare(share) {
		return fmt.Errorf("invalid share name %q", share)
	}
	return os.MkdirAll(SharePath(share), os.ModePerm)
}

func (localProvider) Usage(_ context.Context, share string) (int64, error) {
	dir := setting.RepoRootPath
	if share != LegacyShare {
		dir = SharePath(share)
	}
	var size int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) { // removed while walking
			return nil
		} else if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		size += info.Size()
		return nil
	}) // a share that doesn't exist yet holds 0 bytes
	return size, err
}

// missingProvider is a configured provider this binary doesn't register: it creates and measures nothing.
type missingProvider string

func (p missingProvider) CreateShare(context.Context, string) error {
	return fmt.Errorf("storage provider %q is not available", string(p))
}

func (p missingProvider) Usage(context.Context, string) (int64, error) {
	return 0, fmt.Errorf("storage provider %q is not available", string(p))
}
