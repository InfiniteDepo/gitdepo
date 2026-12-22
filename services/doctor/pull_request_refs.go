// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package doctor

import (
	"context"
	"strconv"
	"strings"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"

	"xorm.io/builder"
)

// pullRequestRefs returns the pull requests of repo whose refs/pull/<n>/head exists but whose
// refs/pull-requests/<n>/from is missing or a symbolic ref elsewhere (missing), and those where it is a regular ref
// (regular), which the doctor leaves alone.
func pullRequestRefs(ctx context.Context, repo *repo_model.Repository) (missing, regular []int64, err error) {
	var indexes []int64
	if err := db.GetEngine(ctx).Table("pull_request").Where("base_repo_id = ?", repo.ID).Cols("index").Find(&indexes); err != nil {
		return nil, nil, err
	}
	if len(indexes) == 0 {
		return nil, nil, nil
	}
	out, _, err := git.NewCommand(ctx, "for-each-ref", "--format=%(refname) %(symref)").
		AddDynamicArguments(git.PullPrefix, git.PullRequestsPrefix).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	if err != nil {
		return nil, nil, err
	}
	refs := map[string]string{} // ref → symref target, "" for a regular ref
	for line := range strings.SplitSeq(out, "\n") {
		if ref, target, ok := strings.Cut(line, " "); ok {
			refs[ref] = target
		}
	}
	for _, index := range indexes {
		n := strconv.FormatInt(index, 10)
		head := git.PullPrefix + n + "/head"
		if _, ok := refs[head]; !ok {
			continue
		}
		switch target, ok := refs[git.PullRequestsPrefix+n+"/from"]; {
		case ok && target == "":
			regular = append(regular, index)
		case target != head:
			missing = append(missing, index)
		}
	}
	return missing, regular, nil
}

// checkPullRequestRefs gives every pull request whose refs/pull/<n>/head exists its refs/pull-requests/<n>/from,
// which pull requests from before #654 only get on their next push. Mirrors are left alone: they fetch their refs.
func checkPullRequestRefs(ctx context.Context, logger log.Logger, autofix bool) error {
	numRepos, numMissing, numLinked, numFailed := 0, 0, 0, 0
	if err := db.Iterate(ctx, builder.Eq{"is_mirror": false}, func(ctx context.Context, repo *repo_model.Repository) error {
		missing, regular, err := pullRequestRefs(ctx, repo)
		if err != nil {
			numFailed++
			logger.Warn("%s: unable to read pull request refs: %v", repo.FullName(), err)
			return nil
		}
		for _, index := range regular {
			logger.Warn("%s: %s%d/from is a regular ref, left as it is", repo.FullName(), git.PullRequestsPrefix, index)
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
		for _, index := range missing {
			if err := git.LinkPullRequestRef(ctx, repo.RepoPath(), index); err != nil {
				numFailed++
				logger.Warn("%s: unable to link pull request %d: %v", repo.FullName(), index, err)
				return nil
			}
			numLinked++
		}
		return nil
	}); err != nil {
		logger.Critical("Unable to check pull request refs: %v", err)
		return err
	}
	if autofix {
		logger.Info("Linked %d of %d missing pull request refs in %d repositories; %d repositories failed.", numLinked, numMissing, numRepos, numFailed)
	} else if numMissing > 0 || numFailed > 0 {
		logger.Warn("%d pull requests in %d repositories have no %s<n>/from, %d repositories failed; run with --fix to link them.", numMissing, numRepos, git.PullRequestsPrefix, numFailed)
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
