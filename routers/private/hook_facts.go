// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	git_model "forgejo.org/models/git"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
)

// The checks of a push read the pushed commits through readFact only. Without facts (the default) git runs here, on the
// repository's disk. With [git_pods] PUSH_FACTS the hook, which runs next to the pushed commits, sends what
// neededFacts asked for: the hook states facts, this instance decides (docs/git-pods.md, "Checks of a push").

// readFact gives the answer to fact to read. A fact the hook didn't send is an error, so the push is refused.
func (ctx *preReceiveContext) readFact(fact git.PushFact, read func(io.Reader) error) error {
	if !ctx.useFacts {
		return fact.Read(ctx, ctx.Repo.Repository.RepoPath(), ctx.env, read)
	}
	for _, f := range ctx.opts.Facts {
		if f.Equal(fact) {
			if f.TooLarge {
				return errPushTooLarge
			}
			return read(bytes.NewReader(f.Data))
		}
	}
	return fmt.Errorf("the hook sent no fact %q for the push of %s", fact.Kind, fact.New)
}

// signingConfigDir returns where git's config names the key the server signs with: the repository, whose own config may
// set another key than the server's, or with facts the git home, since the repository isn't read then.
func (ctx *preReceiveContext) signingConfigDir() string {
	if ctx.useFacts {
		return git.HomeDir()
	}
	return ctx.Repo.Repository.RepoPath()
}

type branchFacts struct{ forced, raw, changed git.PushFact }

// branchFacts returns what the rules of a protected branch may need to know about an update of it.
func (ctx *preReceiveContext) branchFacts(oldCommitID, newCommitID string) branchFacts {
	if oldCommitID == ctx.Repo.GetObjectFormat().EmptyObjectID().String() {
		oldCommitID = ""
	}
	return branchFacts{
		forced:  git.PushFact{Kind: git.PushFactForced, Old: oldCommitID, New: newCommitID},
		raw:     git.PushFact{Kind: git.PushFactRaw, Old: oldCommitID, New: newCommitID},
		changed: git.PushFact{Kind: git.PushFactChanged, Old: oldCommitID, New: newCommitID},
	}
}

func (ctx *preReceiveContext) changedFiles(fact git.PushFact) (files []string, err error) {
	err = ctx.readFact(fact, func(r io.Reader) (err error) {
		files, err = git.ReadPathLines(r)
		return err
	})
	return files, err
}

// refusedTooLarge refuses the push if err says that the facts about it are too large to send.
func (ctx *preReceiveContext) refusedTooLarge(err error, branchName string) bool {
	if !errors.Is(err, errPushTooLarge) {
		return false
	}
	ctx.refuse(http.StatusForbidden, "protected_branch", git.BranchPrefix+branchName, fmt.Sprintf("branch %s is protected and the push is too large to check, push it in smaller batches", branchName))
	return true
}

// neededFacts returns the facts the checks of this push read, none for a push that no rule looks into. It writes the
// response and returns false if the rules can't be read. It decides nothing: the checks run once the facts are here.
func (ctx *preReceiveContext) neededFacts() (need []git.PushFact, ok bool) {
	emptyID := ctx.Repo.GetObjectFormat().EmptyObjectID().String()
	add := func(facts ...git.PushFact) {
		for _, fact := range facts {
			if !slices.ContainsFunc(need, fact.Equal) {
				need = append(need, fact)
			}
		}
	}
	var checkedTips []string
	for i, ref := range ctx.opts.RefFullNames {
		oldCommitID, newCommitID := ctx.opts.OldCommitIDs[i], ctx.opts.NewCommitIDs[i]
		if !ref.IsBranch() || newCommitID == emptyID {
			continue
		}
		if !ctx.opts.IsWiki {
			rule, ok := ctx.loadPushRule()
			if !ok {
				return nil, false
			}
			if rule != nil {
				commits, files := ctx.pushRuleFacts(rule, newCommitID, checkedTips)
				if commits != nil {
					add(*commits)
				}
				if files != nil {
					add(*files)
				}
				checkedTips = append(checkedTips, newCommitID)
			}
		}
		rules, err := git_model.GetMatchedProtectedBranchRules(ctx, ctx.Repo.Repository.ID, ref.BranchName())
		if err != nil {
			log.Error("Unable to get protected branch: %s in %-v Error: %v", ref.BranchName(), ctx.Repo.Repository, err)
			ctx.JSON(http.StatusInternalServerError, private.Response{Err: err.Error()})
			return nil, false
		}
		facts := ctx.branchFacts(oldCommitID, newCommitID)
		for _, rule := range rules {
			if oldCommitID != emptyID {
				add(facts.forced)
			}
			if rule.RequireSignedCommits {
				add(facts.raw)
			}
			if len(rule.GetProtectedFilePatterns()) > 0 || len(rule.GetUnprotectedFilePatterns()) > 0 {
				add(facts.changed)
			}
		}
	}
	return need, true
}
