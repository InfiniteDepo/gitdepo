// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repobundle

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// ProjectRestoreOptions choose the project whose repositories are restored from their bundles, the point, and where
// repositories go whose project is gone.
type ProjectRestoreOptions struct {
	GroupID int64              // the project: every repository with a bundle written while it was in it, deleted ones too
	At      timeutil.TimeStamp // each repository's newest bundle written at or before At; 0 for its newest one
	// TargetGroupID is the project a deleted repository is created in when the project of its bundle is gone, belongs
	// to another organization now or isn't recorded; 0 for none (a real run is then refused). It must belong to the
	// bundle's organization, if that is recorded. A repository that exists is never moved.
	TargetGroupID int64
	Force         bool // replace the branches and tags of an existing repository that has some
	DryRun        bool // decide and report only
}

// Project restore actions.
const (
	ActionReplace = "replace refs" // an existing repository gets the branches and tags of the bundle
	ActionCreate  = "create"       // a deleted repository is created again (private) and filled
	ActionSkip    = "skip"
)

// ProjectRestoreEntry is what a project restore does, or a dry run would do, with one repository.
type ProjectRestoreEntry struct {
	RepoID int64 `json:"repo_id"`
	// RepoName is the repository's full name when the chosen bundle was written.
	RepoName      string             `json:"repo_name,omitempty"`
	BundleID      int64              `json:"bundle_id,omitempty"`
	BundleCreated timeutil.TimeStamp `json:"bundle_created,omitempty"`
	// TargetGroupID and Target are the project and the full name the branches and tags go to.
	TargetGroupID int64  `json:"target_project_id,omitempty"`
	Target        string `json:"target,omitempty"`
	Action        string `json:"action"`
	Reason        string `json:"reason,omitempty"` // why a repository is skipped
	NewRepoID     int64  `json:"new_repo_id,omitempty"`
	Done          bool   `json:"done"` // the restore applied the action
	// RefusesRun marks a deleted repository the restore can't place as asked: a real run with one is refused whole
	RefusesRun bool `json:"refuses_run,omitempty"`
}

// ProjectRestoreReport is the result of RestoreProject, one entry per repository by ascending ID.
type ProjectRestoreReport struct {
	DryRun bool                   `json:"dry_run"`
	Repos  []*ProjectRestoreEntry `json:"repos"`
}

// Lines writes the report as text, one line per repository.
func (r *ProjectRestoreReport) Lines() []string {
	lines := make([]string, 0, len(r.Repos))
	for _, e := range r.Repos {
		line := fmt.Sprintf("  repository %d", e.RepoID)
		if e.RepoName != "" {
			line += " (" + e.RepoName + ")"
		}
		if e.BundleID != 0 {
			line += fmt.Sprintf(", bundle %d of %s", e.BundleID, e.BundleCreated.AsTime().UTC().Format("2006-01-02 15:04:05Z"))
		}
		line += ": " + e.Action
		if e.Target != "" {
			line += " " + e.Target
		}
		if e.Reason != "" {
			line += ", " + e.Reason
		}
		if e.RefusesRun {
			line += " (refuses the run)"
		}
		if !r.DryRun && e.Action != ActionSkip && !e.Done {
			line += ", not done"
		}
		if e.NewRepoID != 0 {
			line += fmt.Sprintf(", now repository %d", e.NewRepoID)
		}
		lines = append(lines, util.StripControl(line))
	}
	return lines
}

// planned is a repository of the project with the bundle chosen and where it goes.
type planned struct {
	out   *ProjectRestoreEntry
	b     *repo_model.RepoBundle
	repo  *repo_model.Repository // the existing repository to fill
	group *repo_model.RepoGroup  // or the project to create it in, named name
	owner *user_model.User
	name  string
}

// RestoreProject restores the repositories of a project from their bundles. Each goes back into its current project:
// an existing repository only if it is still in the project (one that moved elsewhere is never moved back), a deleted
// one into the project if it still exists, else into opts.TargetGroupID. Every chosen chain is checked (checksum,
// then git bundle verify) before any repository is changed; then each repository is restored like Restore does. A
// restore with a deleted repository that needs a target project and has none is refused; a dry run reports it.
func RestoreProject(ctx context.Context, doer *user_model.User, opts ProjectRestoreOptions) (*ProjectRestoreReport, error) {
	if !opts.DryRun && setting.GetMaintenance(ctx).ReadOnly() {
		return nil, util.NewPermissionDeniedErrorf("the instance is in maintenance mode")
	}
	if opts.GroupID <= 0 {
		return nil, util.NewInvalidArgumentErrorf("name a project")
	}
	ids, err := repo_model.FindRepoIDsWithBundlesInGroup(ctx, opts.GroupID)
	if err != nil {
		return nil, err
	} else if len(ids) == 0 {
		return nil, util.NewNotExistErrorf("project %d has no bundles", opts.GroupID)
	}
	project, target, err := loadProjects(ctx, opts)
	if err != nil {
		return nil, err
	}

	report := &ProjectRestoreReport{DryRun: opts.DryRun}
	plans := make([]*planned, 0, len(ids))
	for _, id := range ids {
		p, err := decide(ctx, opts, project, target, id)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
		report.Repos = append(report.Repos, p.out)
	}
	if opts.DryRun {
		return report, nil
	}
	if err := refusal(report, plans, "nothing restored"); err != nil {
		return report, err
	}

	tmp, err := repo_module.CreateTemporaryPath("bundle-restore")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := repo_module.RemoveTemporaryPath(tmp); err != nil {
			log.Error("RemoveTemporaryPath: %v", err)
		}
	}()
	// every chain first: a corrupt one changes nothing
	staged := map[int64]string{}
	for _, p := range plans {
		if p.out.Action == ActionSkip {
			continue
		}
		if staged[p.b.ID], err = stage(ctx, tmp, p.b); err != nil {
			return nil, fmt.Errorf("repository %d: %w", p.out.RepoID, err)
		}
	}
	for i, p := range plans {
		if p.out.Action == ActionSkip {
			continue
		}
		// decided again on the rows as they are now: the checks took a while
		if project, target, err = loadProjects(ctx, opts); err == nil {
			p, err = decide(ctx, opts, project, target, p.out.RepoID)
		}
		if err != nil {
			return report, fmt.Errorf("repository %d: %w; so far:\n%s", plans[i].out.RepoID, err, strings.Join(report.Lines(), "\n"))
		}
		report.Repos[i] = p.out
		if err := refusal(report, []*planned{p}, "so far"); err != nil {
			return report, err
		}
		if p.out.Action == ActionSkip {
			continue
		}
		staging, ok := staged[p.b.ID]
		if !ok {
			p.out.Action, p.out.Reason = ActionSkip, "a new bundle was written meanwhile: run the restore again"
			continue
		}
		repo, err := apply(ctx, doer, p.repo, p.owner, p.group, p.name, staging, p.b, opts.Force)
		if errors.Is(err, errMoved) {
			p.out.Action, p.out.Reason = ActionSkip, "moved while the restore ran: not restored"
			continue
		} else if err != nil {
			return report, fmt.Errorf("repository %d: %w; so far:\n%s", p.out.RepoID, err, strings.Join(report.Lines(), "\n"))
		}
		p.out.Done = true
		if p.repo == nil {
			p.out.NewRepoID = repo.ID
		}
	}
	return report, nil
}

// loadProjects loads the restored project (nil if it is gone) and the target project (nil if none was given).
func loadProjects(ctx context.Context, opts ProjectRestoreOptions) (project, target *repo_model.RepoGroup, err error) {
	project, err = repo_model.GetRepoGroupByIDAnyOwner(ctx, opts.GroupID)
	if errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		project = nil
	} else if err != nil {
		return nil, nil, err
	}
	if opts.TargetGroupID != 0 {
		if target, err = repo_model.GetRepoGroupByIDAnyOwner(ctx, opts.TargetGroupID); err != nil {
			return nil, nil, fmt.Errorf("target project %d: %w", opts.TargetGroupID, err)
		}
	}
	return project, target, nil
}

// refusal returns the error that refuses a restore when any of plans is refused, listing them and then the report
// under head.
func refusal(report *ProjectRestoreReport, plans []*planned, head string) error {
	var refused []string
	for _, p := range plans {
		if p.out.RefusesRun {
			refused = append(refused, fmt.Sprintf("repository %d: %s", p.out.RepoID, p.out.Reason))
		}
	}
	if len(refused) == 0 {
		return nil
	}
	return util.NewInvalidArgumentErrorf("%d repositories can't be restored as asked:\n  %s\n%s:\n%s", len(refused),
		strings.Join(refused, "\n  "), head, strings.Join(report.Lines(), "\n"))
}

// decide chooses the bundle of repository repoID and what the restore does with it. project is the restored project,
// nil if it is gone; target the explicit target project, nil if none was given.
func decide(ctx context.Context, opts ProjectRestoreOptions, project, target *repo_model.RepoGroup, repoID int64) (*planned, error) {
	p := &planned{out: &ProjectRestoreEntry{RepoID: repoID, Action: ActionSkip}}
	skip := func(reason string) *planned {
		p.out.Reason = reason
		return p
	}
	b, err := Target(ctx, RestoreOptions{SourceRepoID: repoID, At: opts.At})
	if errors.Is(err, util.ErrNotExist) {
		return skip("no bundle written at or before that time"), nil
	} else if err != nil {
		return nil, err
	}
	p.b = b
	p.out.RepoName, p.out.BundleID, p.out.BundleCreated = b.RepoName, b.ID, b.CreatedUnix
	known := b.OwnerID != 0
	if known && b.GroupID != opts.GroupID {
		return skip("not in the project at that point"), nil
	}

	// a project that moved to another organization (or whose ID now names another one's) isn't the bundle's home
	home := project
	if known && project != nil && project.OwnerID != b.OwnerID {
		home = nil
	}

	repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, repoID)
	if err == nil {
		switch {
		case repo.IsTrashed():
			return skip("in the trash"), nil
		case project == nil || repo.OwnerID != project.OwnerID || repo.GroupID != project.ID:
			return skip("lives at " + repo.FullName() + " now: not moved"), nil
		case home == nil:
			return skip("the project now belongs to another organization: not restored in place"), nil
		}
		if err := checkTarget(repo, b); err != nil {
			return skip(err.Error()), nil
		}
		if !opts.Force {
			refs, err := readRefs(ctx, repo.RepoPath())
			if err != nil {
				return nil, err
			} else if len(refs) > 0 {
				return skip("has branches or tags: force replaces them"), nil
			}
		}
		p.repo, p.group = repo, project
		p.out.Action, p.out.TargetGroupID, p.out.Target = ActionReplace, project.ID, repo.FullName()
		return p, nil
	} else if !repo_model.IsErrRepoNotExist(err) {
		return nil, err
	}

	refuse := func(reason string) *planned {
		p.out.RefusesRun = true
		return skip(reason)
	}
	dest := home
	switch {
	case !known && target == nil:
		return refuse("the bundle doesn't record its project: give a target project"), nil
	case !known:
		dest = target // any explicit target: the bundle names no organization
	case home != nil:
	case target == nil && project != nil:
		return refuse("the project now belongs to another organization: give a target project"), nil
	case target == nil:
		return refuse("the project is gone: give a target project"), nil
	case target.OwnerID != b.OwnerID:
		return refuse(fmt.Sprintf("the target project belongs to another organization than the repository (%d)", b.OwnerID)), nil
	default:
		dest = target
	}
	if p.owner, err = user_model.GetUserByID(ctx, dest.OwnerID); user_model.IsErrUserNotExist(err) {
		return refuse(fmt.Sprintf("the organization of project %d is gone or in the trash", dest.ID)), nil
	} else if err != nil {
		return nil, err
	}
	name := path.Base(b.RepoName)
	if taken, err := repo_model.IsNameTaken(ctx, dest.OwnerID, dest.ID, name); err != nil {
		return nil, err
	} else if taken {
		return skip(fmt.Sprintf("the name %s is taken in %s/%s", name, p.owner.Name, dest.Name)), nil
	}
	p.group, p.name = dest, name
	p.out.Action, p.out.TargetGroupID, p.out.Target = ActionCreate, dest.ID, p.owner.Name+"/"+dest.Name+"/"+name
	return p, nil
}
