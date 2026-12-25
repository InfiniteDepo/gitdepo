// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package backup runs backup policies (#26): on their schedule, each writes the repository bundles of its scope
// (services/repobundle) to a storage profile, in the policy's storage tier, with a catalog per run.
package backup

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	audit_model "forgejo.org/models/audit"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	robfig "github.com/robfig/cron/v3"
)

// PolicyOptions are the settings of a policy; repositories and organizations are named. A nil Repos or Orgs keeps
// the policy's (an update), and one in the trash stays in the scope when its name is sent back; none is added.
type PolicyOptions struct {
	Name     string
	Repos    []string // owner/name or owner/project/name
	Orgs     []string
	Schedule string
	Profile  string
	Prefix   string
	Tier     string
	KeepRuns int
	KeepDays int
	Enabled  bool
}

// MaxScope is the most repositories and organizations a policy names.
const MaxScope = 1000

var (
	policyName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	prefixFormat = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
)

func invalid(format string, args ...any) error {
	return util.NewInvalidArgumentErrorf(format, args...)
}

// nextRun is the first time of the schedule after now.
func nextRun(schedule string, now timeutil.TimeStamp) (timeutil.TimeStamp, error) {
	s, err := robfig.ParseStandard(schedule)
	if err != nil {
		return 0, invalid("schedule: %v", err)
	}
	return timeutil.TimeStamp(s.Next(now.AsTime()).Unix()), nil
}

// fill checks opts and sets the policy's fields from them.
func fill(ctx context.Context, p *backup_model.Policy, opts PolicyOptions) error {
	if !setting.Backups.Enabled {
		return invalid("backup policies need [backups] ENABLED")
	}
	if !policyName.MatchString(opts.Name) {
		return invalid("name: lowercase letters, digits, '.', '-' and '_', at most 64")
	}
	profile := setting.BackupProfiles[opts.Profile]
	if profile == nil {
		return invalid("profile %q: no [backup.profile.%s] in app.ini", opts.Profile, opts.Profile)
	}
	if section := setting.BackupProfileInstanceStorage(profile); section != "" {
		return invalid("profile %q is the storage of [%s]: a backup needs a container or bucket of its own", opts.Profile, section)
	}
	if !storage.ValidTier(profile.Type, opts.Tier) {
		return invalid("tier %q is not a tier of %s", opts.Tier, profile.Type)
	}
	if opts.Prefix = strings.Trim(opts.Prefix, "/"); opts.Prefix != "" &&
		(len(opts.Prefix) > 200 || !prefixFormat.MatchString(opts.Prefix) || slices.Contains(strings.Split(opts.Prefix, "/"), "..") || slices.Contains(strings.Split(opts.Prefix, "/"), ".")) {
		return invalid("prefix: path segments of letters, digits, '.', '-' and '_', at most 200 characters")
	}
	if opts.KeepRuns < 0 || opts.KeepDays < 0 {
		return invalid("retention must not be negative")
	}
	next, err := nextRun(opts.Schedule, timeutil.TimeStampNow())
	if err != nil {
		return err
	}
	names := len(opts.Repos) + len(opts.Orgs) // with what a change keeps
	if opts.Repos == nil {
		names += len(p.RepoIDs)
	}
	if opts.Orgs == nil {
		names += len(p.OrgIDs)
	}
	if names > MaxScope {
		return invalid("a policy names at most %d repositories and organizations", MaxScope)
	}
	repoIDs := p.RepoIDs
	if opts.Repos != nil {
		repoIDs = make([]int64, 0, len(opts.Repos))
	}
	var trashed map[string]int64 // the scope's entries in the trash, loaded once and only if a name isn't found
	for _, name := range opts.Repos {
		if repo, err := repo_model.GetRepositoryByFullName(ctx, name); err == nil {
			repoIDs = append(repoIDs, repo.ID)
			continue
		}
		if trashed == nil {
			var repos []*repo_model.Repository
			if err := db.GetEngine(ctx).In("id", p.RepoIDs).Where("trashed_unix != 0").Find(&repos); err != nil {
				return err
			}
			trashed = make(map[string]int64, len(repos))
			for _, repo := range repos {
				trashed[strings.ToLower(repo.FullName())] = repo.ID
			}
		}
		id, ok := trashed[strings.ToLower(name)]
		if !ok {
			return invalid("repository %q does not exist", name)
		}
		repoIDs = append(repoIDs, id)
	}
	orgIDs := p.OrgIDs
	if opts.Orgs != nil {
		orgIDs = make([]int64, 0, len(opts.Orgs))
	}
	trashed = nil
	for _, name := range opts.Orgs {
		if org, err := organization.GetOrgByName(ctx, name); err == nil {
			orgIDs = append(orgIDs, org.ID)
			continue
		}
		if trashed == nil {
			orgs, err := user_model.GetUsersByIDs(ctx, p.OrgIDs) // those in the trash too
			if err != nil {
				return err
			}
			trashed = make(map[string]int64, len(orgs))
			for _, org := range orgs {
				if org.TrashedUnix != 0 {
					trashed[org.LowerName] = org.ID
				}
			}
		}
		id, ok := trashed[strings.ToLower(name)]
		if !ok {
			return invalid("organization %q does not exist", name)
		}
		orgIDs = append(orgIDs, id)
	}
	if len(repoIDs)+len(orgIDs) == 0 {
		return invalid("name at least one repository or organization")
	}
	slices.Sort(repoIDs)
	slices.Sort(orgIDs)
	p.Name, p.Schedule, p.Profile, p.Prefix, p.Tier = opts.Name, opts.Schedule, opts.Profile, opts.Prefix, opts.Tier
	p.RepoIDs, p.OrgIDs = slices.Compact(repoIDs), slices.Compact(orgIDs)
	p.KeepRuns, p.KeepDays, p.Enabled, p.NextRunUnix = opts.KeepRuns, opts.KeepDays, opts.Enabled, next
	return nil
}

// Options returns the settings of a policy with its repositories and organizations named, those in the trash
// included; deleted ones are left out.
func Options(ctx context.Context, p *backup_model.Policy) (PolicyOptions, error) {
	opts := PolicyOptions{
		Name: p.Name, Schedule: p.Schedule, Profile: p.Profile, Prefix: p.Prefix, Tier: p.Tier,
		KeepRuns: p.KeepRuns, KeepDays: p.KeepDays, Enabled: p.Enabled, Repos: []string{}, Orgs: []string{},
	}
	for _, id := range p.RepoIDs {
		repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, id)
		if repo_model.IsErrRepoNotExist(err) {
			continue
		} else if err != nil {
			return opts, err
		}
		opts.Repos = append(opts.Repos, repo.FullName())
	}
	for _, id := range p.OrgIDs {
		org, err := user_model.GetUserByIDIncludingTrashed(ctx, id)
		if user_model.IsErrUserNotExist(err) {
			continue
		} else if err != nil {
			return opts, err
		}
		opts.Orgs = append(opts.Orgs, org.Name)
	}
	slices.Sort(opts.Orgs)
	return opts, nil
}

// target is where a policy's objects go, resolved from its profile: two profiles can name the same place.
func target(p *backup_model.Policy) string {
	cfg := setting.BackupProfiles[p.Profile]
	if cfg == nil {
		return "profile:" + p.Profile
	}
	base := cfg.MinioConfig.BasePath
	if cfg.Type == setting.AzureBlobStorageType {
		base = cfg.AzureBlobConfig.BasePath
	}
	return strings.Join([]string{cfg.Place(), strings.Trim(base, "/"), p.Prefix}, "\x00")
}

// checkTarget refuses the target of another policy. Objects are below the policy's ID, so policies never share
// one, but a second policy on the same place is a mistake.
func checkTarget(ctx context.Context, p *backup_model.Policy) error {
	policies, err := backup_model.FindPolicies(ctx)
	if err != nil {
		return err
	}
	for _, o := range policies {
		if o.ID != p.ID && target(o) == target(p) {
			return invalid("policy %q has the same target: use another prefix", o.Name)
		}
	}
	return nil
}

func auditData(p *backup_model.Policy) map[string]any {
	return map[string]any{
		"name": p.Name, "schedule": p.Schedule, "profile": p.Profile, "prefix": p.Prefix, "tier": p.Tier,
		"keep_runs": p.KeepRuns, "keep_days": p.KeepDays, "enabled": p.Enabled, "repo_ids": p.RepoIDs, "org_ids": p.OrgIDs,
	}
}

func record(ctx context.Context, action string, p *backup_model.Policy, data map[string]any) error {
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, TargetType: "backup_policy", TargetID: p.ID, TargetName: p.Name, Data: data,
	})
}

// CreatePolicy creates a policy; its first run is the first time of its schedule.
func CreatePolicy(ctx context.Context, opts PolicyOptions) (*backup_model.Policy, error) {
	p := new(backup_model.Policy)
	if err := fill(ctx, p, opts); err != nil {
		return nil, err
	}
	return p, db.WithTx(ctx, func(ctx context.Context) error {
		if err := checkTarget(ctx, p); err != nil {
			return err
		}
		if _, err := backup_model.GetPolicyByName(ctx, p.Name); err == nil {
			return invalid("a backup policy %q exists", p.Name)
		} else if !errors.Is(err, util.ErrNotExist) {
			return err
		}
		if err := db.Insert(ctx, p); err != nil {
			return err
		}
		return record(ctx, "admin.backup_policy.created", p, auditData(p))
	})
}

// UpdatePolicy changes a policy. Its profile and prefix can't change: its objects are there.
func UpdatePolicy(ctx context.Context, name string, opts PolicyOptions) (*backup_model.Policy, error) {
	var p *backup_model.Policy
	return p, db.WithTx(ctx, func(ctx context.Context) (err error) {
		if p, err = backup_model.GetPolicyByName(ctx, name); err != nil {
			return err
		}
		if opts.Name != p.Name {
			return invalid("a policy can't be renamed")
		}
		if opts.Profile != p.Profile || strings.Trim(opts.Prefix, "/") != p.Prefix {
			return invalid("the profile and prefix of a policy can't change")
		}
		before := auditData(p)
		if err := fill(ctx, p, opts); err != nil {
			return err
		}
		changes := audit_model.Changes(before, auditData(p))
		if _, err := db.GetEngine(ctx).ID(p.ID).AllCols().Update(p); err != nil || changes == nil {
			return err
		}
		changes["name"] = p.Name
		return record(ctx, "admin.backup_policy.updated", p, changes)
	})
}

// DeletePolicy deletes a policy, its runs and the rows of its objects; the objects in its target are kept. A policy
// that is running is refused.
func DeletePolicy(ctx context.Context, name string) error {
	p, err := backup_model.GetPolicyByName(ctx, name)
	if err != nil {
		return err
	}
	ok, held, release, err := globallock.TryLock(ctx, lockKey(p.ID))
	if err != nil {
		return err
	}
	if !ok {
		return ErrRunning
	}
	defer release()
	return db.WithTx(held, func(ctx context.Context) error {
		if err := backup_model.DeletePolicy(ctx, p.ID); err != nil {
			return err
		}
		return record(ctx, "admin.backup_policy.deleted", p, auditData(p))
	})
}

func lockKey(policyID int64) string {
	return fmt.Sprintf("backup_policy_%d", policyID)
}
