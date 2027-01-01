// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package repopaths reads the files a repository keeps its settings in (funding, templates, .editorconfig): the
// first path a commit has of a few candidates, with its content.
package repopaths

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"iter"
	"strings"
	"time"

	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// An answer is kept in the cache up to maxCached, for at most shortTTL. One to keep (see Find) stays as long as a
// last commit: there is one for a repository and a query, and the next one replaces it.
const (
	maxCached = 256 << 10
	shortTTL  = time.Hour
)

// Find yields what the commit commitID (a full ID) of repo has of q, or with "" the head of its default branch: see
// git.PathQuery. It ends with git.ErrNotExist without such a commit or branch. The caller has checked permissions.
// gitRepo is the open repository, or nil for one this opens when it reads it; the caller must not use it before the
// last path is yielded.
//
// For a repository on a routed share its Git pod reads the paths with one operation, and the main instance reads
// the rest, or all of them, itself when the pod fails. The answer is kept in the cache, and the head of the default
// branch is taken from the database, so the next request for the same paths needs no call to the pod.
//
// keep is for the few queries pages make of the head of the default branch whatever a reader asks (never one with a
// path a reader gives): their answer stays until the next one replaces it. A push to the default branch asks for
// them (services/repository CacheRef), so a page finds them there.
func Find(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID string, q git.PathQuery, keep bool) iter.Seq2[*git.PathFound, error] {
	return func(yield func(*git.PathFound, error) bool) {
		routed := gitpod.Routed(repo.StorageShare)
		head := false
		if routed {
			if branch, err := git_model.GetBranch(ctx, repo.ID, repo.DefaultBranch); err == nil && !branch.IsDeleted && (commitID == "" || commitID == branch.CommitID) {
				commitID, head = branch.CommitID, true
			}
		}
		conn := cache.GetCache()
		key := ""
		ttl := min(shortTTL, setting.CacheService.LastCommit.TTL)
		if routed && commitID != "" && conn != nil && ttl > 0 {
			key = fmt.Sprintf("paths:%d:%x", repo.ID, sha256.Sum256(fmt.Appendf(nil, "%q %v %q %d", q.Groups, q.Fold, q.Exts, q.Limit)))
			if keep && head {
				ttl = setting.CacheService.LastCommit.TTL
			} else {
				key += ":" + commitID
			}
			// the answer follows the commit it is of
			if cached, ok := conn.Get(key).(string); ok && strings.HasPrefix(cached, commitID+"\n") {
				var found []*git.PathFound
				whole := true
				for f, err := range git.ReadPaths(bufio.NewReader(strings.NewReader(cached[len(commitID)+1:]))) {
					if whole = err == nil; whole {
						found = append(found, f)
					}
				}
				if whole {
					for _, f := range found {
						if !yield(f, nil) {
							return
						}
					}
					return
				}
			}
		}

		yielded := 0
		for _, inPod := range []bool{true, false} {
			var failed error
			kept := &bytes.Buffer{}
			skip := yielded
			body := start(ctx, repo, gitRepo, gitpod.PathsOp(commitID, q, skip), inPod, func(from *git.Repository, w io.Writer) error {
				// without a commit the operation isn't valid, so it runs here, where the branch is looked up
				id := commitID
				if id == "" {
					var err error
					if id, err = from.GetBranchCommitID(repo.DefaultBranch); err != nil {
						return err
					}
				}
				return from.WritePaths(id, q, skip, w)
			})
			for f, err := range git.ReadPaths(bufio.NewReader(io.TeeReader(body, &upTo{kept, maxCached + 1}))) {
				if failed = err; err != nil {
					break
				}
				yielded++
				if !yield(f, nil) {
					body.stop()
					return
				}
			}
			body.stop()
			if failed == nil {
				if key != "" && inPod && kept.Len() <= maxCached {
					if err := conn.Put(key, commitID+"\n"+kept.String(), int64(ttl.Seconds())); err != nil {
						log.Error("Unable to cache paths of %-v: %v", repo, err)
					}
				}
				return
			}
			if !inPod || !routed || commitID == "" || git.IsErrNotExist(failed) || ctx.Err() != nil {
				yield(nil, failed)
				return
			}
			log.Error("Paths of %-v are read here, its Git pod failed: %v", repo, failed)
		}
	}
}

// First returns the first of the paths the commit commitID of repo has (with "" the head of its default branch), with
// its content when it is a file of up to limit bytes (0 for any size). It is git.ErrNotExist when the commit has
// none of them; see Find.
func First(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID string, limit int64, paths ...string) (*git.PathFound, error) {
	var first *git.PathFound
	// read to the end, so the answer is whole and kept
	for f, err := range Find(ctx, repo, gitRepo, commitID, git.PathQuery{Groups: [][]string{paths}, Limit: limit}, false) {
		if err != nil {
			return nil, err
		}
		first = f
	}
	if first == nil {
		return nil, git.ErrNotExist{RelPath: paths[0]}
	}
	return first, nil
}

// FundingCandidates are the funding config files, considered in this order. When a file is found
// matching one of these (case-insensitive) paths, it is treated as the config
// and others are ignored.
//
// If that config is invalid, the other candidates are still ignored. This is
// because a funding file in one of the more specific .forgejo or .github
// directories is more likely to have intentional meaning than one at the
// repository root, so users would probably expect this degree of strictness.
var FundingCandidates = []string{
	".forgejo/FUNDING.yaml",
	".forgejo/FUNDING.yml",
	".github/FUNDING.yaml",
	".github/FUNDING.yml",
	"FUNDING.yaml",
	"FUNDING.yml",
}

// Settings is what the head of the default branch of a repository has of the files that pages of the repository
// look at whatever they show: nil for one it lacks.
type Settings struct {
	Funding      *git.PathFound // the first of FundingCandidates
	Editorconfig *git.PathFound // .editorconfig
}

// DefaultBranchSettings reads the Settings of repo with one operation for both, once in a request; see Find. A file
// of setting.UI.MaxDisplayFileSize or more comes without its content (Content reads it).
func DefaultBranchSettings(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) (*Settings, error) {
	return SettingsAt(ctx, repo, gitRepo, "")
}

// SettingsAt is DefaultBranchSettings for the commit commitID, "" for the head of the default branch.
func SettingsAt(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID string) (*Settings, error) {
	return cache.GetWithContextCache(ctx, "repo_settings_files:"+commitID, repo.ID, func() (*Settings, error) {
		s := &Settings{}
		q := git.PathQuery{Groups: [][]string{FundingCandidates, {".editorconfig"}}, Fold: 1, Limit: setting.UI.MaxDisplayFileSize - 1}
		for f, err := range Find(ctx, repo, gitRepo, commitID, q, true) {
			switch {
			case err != nil:
				return nil, err
			case f.Group == 0:
				s.Funding = f
			default:
				s.Editorconfig = f
			}
		}
		return s, nil
	})
}

// upTo keeps the first n bytes written to it.
type upTo struct {
	buf *bytes.Buffer
	n   int
}

func (u *upTo) Write(p []byte) (int, error) {
	u.buf.Write(p[:min(len(p), u.n-u.buf.Len())])
	return len(p), nil
}

// reading is the output of an operation while it runs.
type reading struct {
	io.Reader
	stop func() // ends the operation if it still runs and waits for it: it may use the caller's open repository
}

// Content returns the content of a file Find found: what came with it, or, for a file that came without (see
// git.PathQuery.Limit), what one more operation reads.
func Content(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, f *git.PathFound) ([]byte, error) {
	if f.HasContent {
		return f.Content, nil
	}
	if !f.IsFile() {
		return nil, fmt.Errorf("%s is not a file", f.Path)
	}
	for _, inPod := range []bool{true, false} {
		body := start(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpBlob, Commit: f.ID}, inPod, func(from *git.Repository, w io.Writer) error {
			return from.WriteBlob(f.ID, w)
		})
		content, err := io.ReadAll(body)
		body.stop()
		if err == nil && int64(len(content)) != f.Size {
			err = io.ErrUnexpectedEOF
		}
		if err == nil || !inPod || !gitpod.Routed(repo.StorageShare) || ctx.Err() != nil {
			return content, err
		}
		log.Error("%s of %-v is read here, its Git pod failed: %v", f.Path, repo, err)
	}
	return nil, nil // not reached
}

// start runs op in the Git pod of repo when inPod and one takes it, else local here, on the open repository.
func start(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, op gitpod.Op, inPod bool, local func(from *git.Repository, w io.Writer) error) *reading {
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { // no handler's recover reaches this goroutine
			if p := recover(); p != nil {
				log.Error("Operation %s of repository %d: panic: %v\n%s", op.Name, repo.ID, p, log.Stack(2))
				_ = w.CloseWithError(fmt.Errorf("operation %s: panic: %v", op.Name, p))
			}
		}()
		share := repo.StorageShare
		if !inPod {
			share = "" // no share without a name is routed
		}
		_ = w.CloseWithError(gitpod.RunOp(ctx, share, repo.StorageFolder, false, op, false, w, func() error {
			from := gitRepo
			if from == nil {
				opened, err := gitrepo.OpenRepository(ctx, repo)
				if err != nil {
					return err
				}
				defer opened.Close()
				from = opened
			}
			return local(from, w)
		}))
	}()
	return &reading{Reader: r, stop: func() {
		cancel()
		_ = r.Close()
		<-done
	}}
}
