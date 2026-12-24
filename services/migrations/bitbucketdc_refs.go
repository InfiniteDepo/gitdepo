// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/services/pull"
)

// bitbucketRefs is what a later run did to the branches and tags of an imported repository.
type bitbucketRefs struct {
	updated, created, tags int
	forced                 []string          // unprotected branches moved to a tip that doesn't contain gitdepo's
	kept                   map[string]string // ref -> why Bitbucket's tip wasn't applied
}

func (r *bitbucketRefs) keep(ref, reason string) {
	r.kept[ref] = reason
}

// bitbucketRemote returns a git command that reaches the Bitbucket server with the token (refusing redirects) and
// its environment.
func bitbucketRemote(ctx context.Context, cloneURL, token string) (*git.Command, []string, error) {
	header := ""
	if token != "" {
		header = "Bearer " + token
	}
	env, err := git.AuthorizationEnv(cloneURL, header)
	if err != nil {
		return nil, nil, err
	}
	cmd := git.NewCommand(ctx, "-c", "http.followRedirects=false")
	if setting.Migrations.SkipTLSVerify {
		cmd.AddArguments("-c", "http.sslVerify=false")
	}
	return cmd, env, nil
}

func runBitbucketRemote(repo *repo_model.Repository, cmd *git.Command, env []string) (string, error) {
	stdout, stderr, err := cmd.RunStdString(&git.RunOpts{Dir: repo.RepoPath(), Env: env, Timeout: 30 * time.Minute})
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, util.SanitizeCredentialURLs(stderr))
	}
	return stdout, nil
}

// parseRefs reads "<sha> <ref>" lines (ls-remote and for-each-ref), leaving out peeled tags.
func parseRefs(out string) map[string]string {
	refs := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			sha, ref, ok = strings.Cut(strings.TrimSpace(line), " ")
		}
		if ok && !strings.HasSuffix(ref, "^{}") {
			refs[ref] = sha
		}
	}
	return refs
}

func localRefs(ctx context.Context, repo *repo_model.Repository, prefixes ...string) (map[string]string, error) {
	out, _, err := git.NewCommand(ctx, "for-each-ref", "--format=%(objectname) %(refname)").AddDynamicArguments(prefixes...).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	return parseRefs(out), err
}

// refreshBitbucketRefs brings the branches and tags of an imported repository up to Bitbucket's: new ones are added,
// a branch Bitbucket moved forward follows it, and the rest is reported, never lost. A protected branch, or any branch
// gitdepo has commits on that Bitbucket's tip doesn't contain, only moves forward; an unprotected one Bitbucket
// rewrote follows it and is named in the report. A tag Bitbucket moved keeps gitdepo's commit; a branch or tag
// deleted in Bitbucket is kept. It changes nothing when Bitbucket has nothing new.
func refreshBitbucketRefs(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, cloneURL, token string) (*bitbucketRefs, []string, error) {
	r := &bitbucketRefs{kept: map[string]string{}}
	cmd, env, err := bitbucketRemote(ctx, cloneURL, token)
	if err != nil {
		return nil, nil, err
	}
	out, err := runBitbucketRemote(repo, cmd.AddArguments("ls-remote", "--heads", "--tags").AddDashesAndList(cloneURL), env)
	if err != nil {
		return nil, nil, fmt.Errorf("listing the branches and tags: %w", err)
	}
	remote := parseRefs(out)
	local, err := localRefs(ctx, repo, "refs/heads/", "refs/tags/")
	if err != nil {
		return nil, nil, err
	}
	var deleted []string
	for ref := range local {
		if _, ok := remote[ref]; !ok {
			deleted = append(deleted, ref)
		}
	}
	slices.Sort(deleted)
	news := false
	for ref, sha := range remote {
		news = news || local[ref] != sha
	}
	if !news {
		return r, deleted, nil
	}

	ctx, release, err := repo_module.LockWrite(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	defer func() {
		if err := dropBitbucketDeltaRefs(context.WithoutCancel(ctx), repo); err != nil {
			log.Error("Bitbucket import: removing %s of %s: %v", bitbucketDeltaRef, repo.FullName(), err)
		}
	}()
	if err := dropBitbucketDeltaRefs(ctx, repo); err != nil {
		return nil, nil, err
	}
	if cmd, env, err = bitbucketRemote(ctx, cloneURL, token); err != nil {
		return nil, nil, err
	}
	if _, err := runBitbucketRemote(repo, cmd.AddArguments("fetch", "--no-tags", "--quiet").
		AddDashesAndList(cloneURL, "+refs/heads/*:"+bitbucketDeltaRef+"heads/*", "+refs/tags/*:"+bitbucketDeltaRef+"tags/*"), env); err != nil {
		return nil, nil, fmt.Errorf("fetching the branches and tags: %w", err)
	}
	fetched, err := localRefs(ctx, repo, bitbucketDeltaRef+"heads/", bitbucketDeltaRef+"tags/")
	if err != nil {
		return nil, nil, err
	}
	if local, err = localRefs(ctx, repo, "refs/heads/", "refs/tags/"); err != nil { // as it is under the lock
		return nil, nil, err
	}
	var moved []string // branches whose tip changed
	for _, from := range slices.Sorted(maps.Keys(fetched)) {
		ref := "refs/" + strings.TrimPrefix(from, bitbucketDeltaRef)
		tip, old := fetched[from], local[ref]
		if tip == old {
			continue
		}
		tag := strings.HasPrefix(ref, "refs/tags/")
		if old != "" && tag {
			r.keep(ref, "the tag points to another commit in Bitbucket: gitdepo's kept")
			continue
		}
		if old != "" {
			base, _, err := git.NewCommand(ctx, "merge-base").AddDynamicArguments(old, tip).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			base = strings.TrimSpace(base)
			switch {
			case err == nil && base == tip:
				continue // gitdepo is ahead: nothing to take
			case err == nil && base == old: // a fast-forward
			default:
				protected, err := git_model.IsBranchProtected(ctx, repo.ID, strings.TrimPrefix(ref, "refs/heads/"))
				if err != nil {
					return nil, nil, err
				}
				if protected {
					r.keep(ref, "the protected branch doesn't fast-forward to Bitbucket's tip: gitdepo's kept")
					continue
				}
				r.forced = append(r.forced, strings.TrimPrefix(ref, "refs/heads/"))
			}
		}
		cmd := git.NewCommand(ctx, "update-ref", "--no-deref").AddDynamicArguments(ref, tip)
		if old == "" {
			cmd.AddDynamicArguments(git.ObjectFormatFromName(repo.ObjectFormatName).EmptyObjectID().String())
		} else {
			cmd.AddDynamicArguments(old)
		}
		if _, _, err := cmd.RunStdString(&git.RunOpts{Dir: repo.RepoPath()}); err != nil {
			r.keep(ref, "changed in gitdepo meanwhile: Bitbucket's tip not applied")
			continue
		}
		switch {
		case tag:
			r.tags++
		case old == "":
			r.created++
		default:
			r.updated++
			moved = append(moved, strings.TrimPrefix(ref, "refs/heads/"))
		}
	}
	if r.updated+r.created+r.tags > 0 {
		if err := syncBitbucketRefs(ctx, doer, repo, moved); err != nil {
			return nil, nil, err
		}
	}
	return r, deleted, nil
}

// syncBitbucketRefs brings the branch and release rows in step with the refs, and checks again the open pull requests
// into the branches that moved.
func syncBitbucketRefs(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, moved []string) error {
	gitRepo, err := gitrepo.OpenRepository(ctx, repo)
	if err != nil {
		return err
	}
	defer gitRepo.Close()
	if _, err := repo_module.SyncRepoBranchesWithRepo(ctx, repo, gitRepo, doer.ID); err != nil {
		return err
	}
	if err := repo_module.SyncReleasesWithTags(ctx, repo, gitRepo); err != nil {
		return err
	}
	if err := repo_module.UpdateRepoSize(ctx, repo); err != nil {
		log.Error("Bitbucket import: size of %s: %v", repo.FullName(), err)
	}
	if len(moved) == 0 {
		return nil
	}
	var prs []*issues_model.PullRequest
	if err := db.GetEngine(ctx).Join("INNER", "issue", "issue.id = pull_request.issue_id").
		Where("pull_request.base_repo_id = ? AND issue.is_closed = ?", repo.ID, false).In("pull_request.base_branch", moved).Find(&prs); err != nil {
		return err
	}
	for _, pr := range prs {
		pull.AddToTaskQueue(ctx, pr)
	}
	return nil
}

// addBitbucketRefsReport adds what the refresh did and kept to the report.
func addBitbucketRefsReport(report *BitbucketImportReport, ritem *BitbucketImportItem, r *bitbucketRefs, deleted []string) {
	if r.updated+r.created+r.tags > 0 {
		reason := fmt.Sprintf("%d branches updated, %d new branches, %d new tags", r.updated, r.created, r.tags)
		if len(r.forced) > 0 {
			reason += "; rewritten in Bitbucket and followed: " + strings.Join(r.forced, ", ")
		}
		report.Items = append(report.Items, &BitbucketImportItem{Kind: "refs", Bitbucket: ritem.Bitbucket, Name: ritem.Name, Status: BitbucketUpdated, Reason: util.StripControl(reason)})
	}
	for _, ref := range deleted {
		r.keep(ref, "deleted in Bitbucket: kept in gitdepo")
	}
	for _, ref := range slices.Sorted(maps.Keys(r.kept)) {
		kind, name := "branch", strings.TrimPrefix(ref, "refs/heads/")
		if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
			kind, name = "tag", tag
		}
		report.Items = append(report.Items, &BitbucketImportItem{
			Kind: kind, Bitbucket: util.StripControl(ritem.Bitbucket + " " + name), Name: util.StripControl(ritem.Name + " " + name),
			Status: BitbucketPartial, Reason: r.kept[ref],
		})
	}
}
