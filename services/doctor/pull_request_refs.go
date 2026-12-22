// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package doctor

import (
	"context"
	"strings"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
)

// missingPullRequestRefs returns the indexes of the pull requests of the repository at dir whose refs/pull/<n>/head
// has no refs/pull-requests/<n>/from pointing at it.
func missingPullRequestRefs(ctx context.Context, dir string) ([]string, error) {
	out, _, err := git.NewCommand(ctx, "for-each-ref", "--format=%(refname) %(symref)").
		AddDynamicArguments(git.PullPrefix, git.PullRequestsPrefix).RunStdString(&git.RunOpts{Dir: dir})
	if err != nil {
		return nil, err
	}
	var heads []string
	linked := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		ref, target, _ := strings.Cut(line, " ")
		if n, ok := strings.CutPrefix(ref, git.PullPrefix); ok && strings.HasSuffix(n, "/head") {
			heads = append(heads, strings.TrimSuffix(n, "/head"))
		} else if n, ok := strings.CutPrefix(ref, git.PullRequestsPrefix); ok && target == git.PullPrefix+strings.TrimSuffix(n, "/from")+"/head" {
			linked[strings.TrimSuffix(n, "/from")] = true
		}
	}
	var missing []string
	for _, n := range heads {
		if !linked[n] {
			missing = append(missing, n)
		}
	}
	return missing, nil
}

// checkPullRequestRefs gives every pull request whose refs/pull/<n>/head exists its refs/pull-requests/<n>/from,
// which pull requests from before #654 only get on their next push.
func checkPullRequestRefs(ctx context.Context, logger log.Logger, autofix bool) error {
	numRepos, numMissing := 0, 0
	if err := iterateRepositories(ctx, func(repo *repo_model.Repository) error {
		missing, err := missingPullRequestRefs(ctx, repo.RepoPath())
		if err != nil {
			logger.Warn("%s: unable to list pull request refs: %v", repo.FullName(), err)
			return nil
		}
		if len(missing) == 0 {
			return nil
		}
		numRepos++
		numMissing += len(missing)
		if !autofix {
			logger.Info("%s: %d pull requests have no %s<n>/from", repo.FullName(), len(missing), git.PullRequestsPrefix)
			return nil
		}
		for _, n := range missing {
			if _, _, err := git.NewCommand(ctx, "symbolic-ref").
				AddDynamicArguments(git.PullRequestsPrefix+n+"/from", git.PullPrefix+n+"/head").
				RunStdString(&git.RunOpts{Dir: repo.RepoPath()}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		logger.Critical("Unable to check pull request refs: %v", err)
		return err
	}
	if autofix {
		logger.Info("Linked %d pull request refs in %d repositories.", numMissing, numRepos)
	} else if numMissing > 0 {
		logger.Warn("%d pull requests in %d repositories have no %s<n>/from; run with --fix to link them.", numMissing, numRepos, git.PullRequestsPrefix)
	}
	return nil
}

func init() {
	Register(&Check{
		Title:     "Check that every pull request has refs/pull-requests/<n>/from",
		Name:      "pull-request-refs",
		IsDefault: false,
		Run:       checkPullRequestRefs,
		Priority:  9,
	})
}
