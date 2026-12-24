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

	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	notify_service "forgejo.org/services/notify"
	"forgejo.org/services/pull"
)

// bitbucketRefs is what a later run did to the branches and tags of an imported repository.
type bitbucketRefs struct {
	updated, created, tags int
	forced                 []string          // unprotected branches Bitbucket rewrote, followed
	kept                   map[string]string // ref -> why Bitbucket's tip wasn't applied, reported this run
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

// Why a ref is kept, each with the short code its record stores, so it is reported once per state.
var bitbucketRefKept = map[string]string{
	"deleted":   "deleted in Bitbucket: kept in gitdepo",
	"gone":      "deleted in gitdepo: not brought back",
	"tag":       "the tag points to another commit in Bitbucket: gitdepo's kept",
	"protected": "the protected branch doesn't fast-forward to Bitbucket's tip: gitdepo's kept",
	"both":      "moved in gitdepo and rewritten in Bitbucket: gitdepo's kept",
}

// bitbucketRefState is the state a ref's record stores when the tips differ: why ("ahead" when gitdepo's contains
// Bitbucket's, not reported), Bitbucket's tip and gitdepo's.
func bitbucketRefState(code, bitbucket, local string) string {
	return code + ":" + bitbucket + ":" + local
}

// note records what was seen of the ref: synced, the Bitbucket tip gitdepo's ref was last in step with, and, when
// the tips differ, its state; a kept ref is reported only when its state differs from the one last recorded.
func (r *bitbucketRefs) note(ctx context.Context, repoID int64, rec *repo_model.BitbucketRef, ref, synced, code, bitbucket, local string) error {
	state := ""
	if code != "" {
		state = bitbucketRefState(code, bitbucket, local)
		if why, ok := bitbucketRefKept[code]; ok && (rec == nil || rec.Reported != state) {
			r.keep(ref, why)
		}
	}
	_, err := repo_model.SetBitbucketRef(ctx, repoID, rec, ref, synced, state)
	return err
}

// refreshBitbucketRefs brings the branches and tags of an imported repository up to Bitbucket's: new ones are added,
// a branch Bitbucket moved forward follows it, and the rest is reported once, never lost. A branch Bitbucket rewrote
// follows it only when it is unprotected and gitdepo's tip is still the Bitbucket tip it was last in step with; a tag
// Bitbucket moved, a ref deleted in Bitbucket or one deleted in gitdepo is kept as gitdepo has it. Refs created in
// gitdepo are never Bitbucket's. Only a tip the fetch brought that equals the one Bitbucket listed is applied.
func refreshBitbucketRefs(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, cloneURL, token string) (*bitbucketRefs, error) {
	r := &bitbucketRefs{kept: map[string]string{}}
	cmd, env, err := bitbucketRemote(ctx, cloneURL, token)
	if err != nil {
		return nil, err
	}
	out, err := runBitbucketRemote(repo, cmd.AddArguments("ls-remote", "--heads", "--tags").AddDashesAndList(cloneURL), env)
	if err != nil {
		return nil, fmt.Errorf("listing the branches and tags: %w", err)
	}
	remote := parseRefs(out)
	local, err := localRefs(ctx, repo, "refs/heads/", "refs/tags/")
	if err != nil {
		return nil, err
	}
	records, err := repo_model.FindBitbucketRefs(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	origin, err := repo_model.GetBitbucketOrigin(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	owed := origin != nil && origin.RefsSyncOwed
	for _, name := range slices.Sorted(maps.Keys(records)) {
		if rec := records[name]; rec.Bitbucket != "" && remote[name] == "" {
			code := "deleted"
			if local[name] == "" {
				code = "" // deleted on both sides: nothing to report
			}
			if err := r.note(ctx, repo.ID, rec, name, "", code, "", local[name]); err != nil {
				return nil, err
			}
		}
	}
	var pending []string
	for _, ref := range slices.Sorted(maps.Keys(remote)) {
		tip, old, rec := remote[ref], local[ref], records[ref]
		switch {
		case tip == old:
			if err := r.note(ctx, repo.ID, rec, ref, tip, "", "", ""); err != nil {
				return nil, err
			}
		case old == "" && rec != nil && rec.Bitbucket != "":
			if err := r.note(ctx, repo.ID, rec, ref, rec.Bitbucket, "gone", tip, ""); err != nil {
				return nil, err
			}
		case rec != nil && rec.Reported != "" && strings.HasSuffix(rec.Reported, ":"+tip+":"+old):
			// recorded as it is: nothing new on either side, unless the branch was kept for a rule that is gone
			if strings.HasPrefix(rec.Reported, "protected:") {
				protected, err := git_model.IsBranchProtected(ctx, repo.ID, strings.TrimPrefix(ref, "refs/heads/"))
				if err != nil {
					return nil, err
				}
				if !protected {
					pending = append(pending, ref)
				}
			}
		default:
			pending = append(pending, ref)
		}
	}
	if len(pending) == 0 && !owed {
		return r, nil
	}

	ctx, release, err := repo_module.LockWrite(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer release()
	moved := false
	if len(pending) > 0 {
		if moved, err = applyBitbucketRefs(ctx, r, repo, cloneURL, token, remote, records, pending); err != nil {
			return nil, err
		}
	}
	if moved || owed {
		if err := syncBitbucketRefs(ctx, doer, repo); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// applyBitbucketRefs fetches the pending refs into the temporary namespace and applies each one's tip, under the
// write lock. Before it moves a ref it records that a sync is owed and the tip the ref had, so a run that fails
// later leaves the sync and the push events to the next one.
func applyBitbucketRefs(ctx context.Context, r *bitbucketRefs, repo *repo_model.Repository, cloneURL, token string, remote map[string]string, records map[string]*repo_model.BitbucketRef, pending []string) (bool, error) {
	defer func() {
		if err := dropBitbucketDeltaRefs(context.WithoutCancel(ctx), repo); err != nil {
			log.Error("Bitbucket import: removing %s of %s: %v", bitbucketDeltaRef, repo.FullName(), err)
		}
	}()
	if err := dropBitbucketDeltaRefs(ctx, repo); err != nil {
		return false, err
	}
	cmd, env, err := bitbucketRemote(ctx, cloneURL, token)
	if err != nil {
		return false, err
	}
	if _, err := runBitbucketRemote(repo, cmd.AddArguments("fetch", "--no-tags", "--quiet").
		AddDashesAndList(cloneURL, "+refs/heads/*:"+bitbucketDeltaRef+"heads/*", "+refs/tags/*:"+bitbucketDeltaRef+"tags/*"), env); err != nil {
		return false, fmt.Errorf("fetching the branches and tags: %w", err)
	}
	fetched, err := localRefs(ctx, repo, bitbucketDeltaRef+"heads/", bitbucketDeltaRef+"tags/")
	if err != nil {
		return false, err
	}
	local, err := localRefs(ctx, repo, "refs/heads/", "refs/tags/") // as it is under the lock
	if err != nil {
		return false, err
	}
	owed, moved := false, false
	for _, ref := range pending {
		tip, old, rec := remote[ref], local[ref], records[ref]
		if fetched[bitbucketDeltaRef+strings.TrimPrefix(ref, "refs/")] != tip {
			r.keep(ref, "changed in Bitbucket while reading: run the import again")
			continue
		}
		tag := strings.HasPrefix(ref, "refs/tags/")
		code := ""
		switch {
		case tip == old:
			code = "-" // in step meanwhile
		case old == "" && rec != nil && rec.Bitbucket != "":
			code = "gone"
		case old != "" && tag:
			code = "tag"
		case old != "":
			base, _, err := git.NewCommand(ctx, "merge-base").AddDynamicArguments(old, tip).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			base = strings.TrimSpace(base)
			switch {
			case err == nil && base == tip:
				code = "ahead" // gitdepo's tip contains Bitbucket's: nothing to take
			case err == nil && base == old: // a fast-forward
			default:
				protected, err := git_model.IsBranchProtected(ctx, repo.ID, strings.TrimPrefix(ref, "refs/heads/"))
				switch {
				case err != nil:
					return false, err
				case protected:
					code = "protected"
				case rec == nil || rec.Bitbucket != old:
					code = "both" // gitdepo's tip isn't the last Bitbucket tip it was in step with
				default:
					r.forced = append(r.forced, strings.TrimPrefix(ref, "refs/heads/"))
				}
			}
		}
		switch code {
		case "-":
			err = r.note(ctx, repo.ID, rec, ref, tip, "", "", "")
		case "ahead":
			err = r.note(ctx, repo.ID, rec, ref, tip, code, tip, old)
		case "":
			err = nil
		default:
			synced := ""
			if rec != nil {
				synced = rec.Bitbucket
			}
			err = r.note(ctx, repo.ID, rec, ref, synced, code, tip, old)
		}
		if err != nil || code != "" {
			if err != nil {
				return false, err
			}
			continue
		}
		if !owed {
			if err := repo_model.SetBitbucketRefsSyncOwed(ctx, repo.ID, true); err != nil {
				return false, err
			}
			owed = true
		}
		zero := git.ObjectFormatFromName(repo.ObjectFormatName).EmptyObjectID().String()
		expected := old
		if old == "" {
			expected = zero
		}
		first := rec == nil || rec.SyncFrom == "" // a move of an earlier run whose events aren't sent keeps its start
		if first {
			if rec, err = repo_model.SetBitbucketRefSyncFrom(ctx, repo.ID, rec, ref, expected); err != nil {
				return false, err
			}
		}
		if _, _, err := git.NewCommand(ctx, "update-ref", "--no-deref").AddDynamicArguments(ref, tip, expected).RunStdString(&git.RunOpts{Dir: repo.RepoPath()}); err != nil {
			r.keep(ref, "changed in gitdepo meanwhile: Bitbucket's tip not applied")
			if first {
				if _, err := repo_model.SetBitbucketRefSyncFrom(ctx, repo.ID, rec, ref, ""); err != nil {
					return false, err
				}
			}
			continue
		}
		if err := r.note(ctx, repo.ID, rec, ref, tip, "", "", ""); err != nil {
			return false, err
		}
		switch {
		case tag:
			r.tags++
		case old == "":
			r.created++
		default:
			r.updated++
		}
		moved = true
	}
	return moved, nil
}

// syncBitbucketRefs brings the branch and release rows in step with the refs, then sends the push events of the refs
// moved since their recorded start (this run's and those a failed run left) as a mirror sync does, by the repository
// owner, and checks the pull requests from and into the moved branches, which moves the heads of the pull requests
// from them. Once done, no sync and no event is owed.
func syncBitbucketRefs(ctx context.Context, doer *user_model.User, repo *repo_model.Repository) error {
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
	records, err := repo_model.FindBitbucketRefs(ctx, repo.ID)
	if err != nil {
		return err
	}
	local, err := localRefs(ctx, repo, "refs/heads/", "refs/tags/")
	if err != nil {
		return err
	}
	pusher := repo.MustOwner(ctx)
	zero := git.ObjectFormatFromName(repo.ObjectFormatName).EmptyObjectID().String()
	for _, name := range slices.Sorted(maps.Keys(records)) {
		m := struct{ old, tip string }{records[name].SyncFrom, local[name]}
		if m.old == "" || m.tip == "" || m.tip == m.old {
			continue
		}
		refName := git.RefName(name)
		commits := repo_module.NewPushCommits()
		if m.old != zero {
			if list, err := gitRepo.CommitsBetweenIDs(m.tip, m.old); err == nil {
				commits = repo_module.GitToPushCommits(list)
				if len(commits.Commits) > setting.UI.FeedMaxCommitNum {
					commits.Commits = commits.Commits[:setting.UI.FeedMaxCommitNum]
				}
			}
			commits.CompareURL = repo.ComposeCompareURL(m.old, m.tip)
		}
		if head, err := gitRepo.GetCommit(m.tip); err == nil {
			commits.HeadCommit = repo_module.CommitToPushCommit(head)
		}
		notify_service.SyncPushCommits(ctx, pusher, repo, &repo_module.PushUpdateOptions{RefFullName: refName, OldCommitID: m.old, NewCommitID: m.tip}, commits)
		if commits.CompareURL == "" {
			notify_service.SyncCreateRef(ctx, pusher, repo, refName, m.tip)
		}
		if refName.IsBranch() {
			pull.AddTestPullRequestTask(ctx, pusher, repo.ID, refName.BranchName(), true, m.old, m.tip, time.Now().UnixNano())
		}
	}
	if err := repo_model.ClearBitbucketRefsSyncFrom(ctx, repo.ID); err != nil {
		return err
	}
	return repo_model.SetBitbucketRefsSyncOwed(ctx, repo.ID, false)
}

// addBitbucketRefsReport adds what the refresh did and kept to the report.
func addBitbucketRefsReport(report *BitbucketImportReport, ritem *BitbucketImportItem, r *bitbucketRefs) {
	if r.updated+r.created+r.tags > 0 {
		reason := fmt.Sprintf("%d branches updated, %d new branches, %d new tags", r.updated, r.created, r.tags)
		if len(r.forced) > 0 {
			reason += "; rewritten in Bitbucket and followed: " + strings.Join(r.forced, ", ")
		}
		report.Items = append(report.Items, &BitbucketImportItem{Kind: "refs", Bitbucket: ritem.Bitbucket, Name: ritem.Name, Status: BitbucketUpdated, Reason: util.StripControl(reason)})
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

// recordBitbucketRefs records the branches and tags a repository's import cloned as the Bitbucket tips it is in step
// with. A ref without a record is never followed through a rewrite, so a failure here only makes later runs keep more.
func recordBitbucketRefs(ctx context.Context, repo *repo_model.Repository) {
	local, err := localRefs(ctx, repo, "refs/heads/", "refs/tags/")
	if err == nil {
		var records map[string]*repo_model.BitbucketRef
		if records, err = repo_model.FindBitbucketRefs(ctx, repo.ID); err == nil {
			for _, ref := range slices.Sorted(maps.Keys(local)) {
				if _, err = repo_model.SetBitbucketRef(ctx, repo.ID, records[ref], ref, local[ref], ""); err != nil {
					break
				}
			}
		}
	}
	if err != nil {
		log.Error("Bitbucket import: recording the refs of %s: %v", repo.FullName(), err)
	}
}
