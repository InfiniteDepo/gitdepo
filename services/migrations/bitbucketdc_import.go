// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"unicode"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/authz"
	"forgejo.org/services/migrations/allowlist"
)

// BitbucketImportOptions are the options of an import of Bitbucket Data Center projects into an organization.
type BitbucketImportOptions struct {
	Server        string
	Token         string
	Projects      []string // project keys; empty imports every project the token can read
	DryRun        bool
	PullRequests  bool
	KeyExpiry     string // YYYY-MM-DD: the latest expiry of an imported deploy key; empty for none
	SkipUnmapped  bool   // import the rest when a branch permission can't be mapped, instead of stopping
	ArchiveSource bool   // archive (make read-only) every Bitbucket repository that was imported whole
	ImportUsers   bool   // import users, user groups, their memberships and user SSH keys (Bitbucket admin API, site admin doer)
	// RequestsPerSecond caps the REST requests of the run to Bitbucket; 0 is BitbucketDefaultRequestsPerSecond
	RequestsPerSecond float64
}

// String never prints the token.
func (o BitbucketImportOptions) String() string {
	return fmt.Sprintf("{server: %s, projects: %v, dry run: %t, key expiry: %s, archive source: %t, import users: %t, requests per second: %g}", o.Server, o.Projects, o.DryRun, o.KeyExpiry, o.ArchiveSource, o.ImportUsers, o.RequestsPerSecond)
}

// GoString never prints the token.
func (o BitbucketImportOptions) GoString() string {
	return o.String()
}

// The statuses of a BitbucketImportItem.
const (
	BitbucketPlanned  = "planned"
	BitbucketReused   = "reused"
	BitbucketCreated  = "created"
	BitbucketConflict = "conflict"
	BitbucketFailed   = "failed"
	BitbucketSkipped  = "skipped"
)

// BitbucketImportItem is a project, repository, permission or key of an import. Text from the Bitbucket server is
// stripped of control characters.
type BitbucketImportItem struct {
	Kind      string `json:"kind"`             // "project", "repository", "team", "member", "group", "collaborator", "key", "rule", "hook", "branching_model", "permission", "default_reviewers", "required_builds", "merge_strategies", "merge_checks", "pull_request", "build_statuses", "archive", "user", "user_group", "group_member", "ssh_key", "access_token" or "fork"
	Bitbucket string `json:"bitbucket"`        // KEY, KEY/slug, a user or group name, "KEY key 1", ...
	Name      string `json:"name"`             // the path, team, login, user group or key name in gitdepo
	Target    string `json:"target,omitempty"` // the team, repository or project a grant or key lands on
	Access    string `json:"access,omitempty"`
	Expires   string `json:"expires,omitempty"`
	Status    string `json:"status"` // planned, resumed, reused, created, conflict, failed, skipped or partial
	Reason    string `json:"reason,omitempty"`
	OldHTTP   string `json:"old_http,omitempty"`
	OldSSH    string `json:"old_ssh,omitempty"` // display only: never fetched
	OldWeb    string `json:"old_web,omitempty"`
	NewHTTP   string `json:"new_http,omitempty"`
	NewSSH    string `json:"new_ssh,omitempty"`
	NewWeb    string `json:"new_web,omitempty"`

	key, slug, groupName, description string
	defaultBranch                     string // of a repository
	forkOf                            string // of a repository forked in Bitbucket: KEY/slug of its origin
	group                             *repo_model.RepoGroup
	repo                              *repo_model.Repository
	cursor                            *repo_model.BitbucketImportCursor // of a resumed repository
	archive                           *BitbucketImportItem              // of a repository, with --archive-source
	unclean                           bool                              // a repository whose build statuses failed
	repos                             []*BitbucketImportItem
	public                            bool
	bitbucketPermission
}

func (item *BitbucketImportItem) set(status, reason string) {
	item.Status, item.Reason = status, util.StripControl(reason)
}

// BitbucketImportReport is the plan of an import, and once it ran, its outcome.
type BitbucketImportReport struct {
	Items   []*BitbucketImportItem `json:"items"`
	Blocked bool                   `json:"blocked"` // a conflict: nothing was written

	people *bitbucketPeople // with --import-users
}

// bitbucketImportKey is the global lock of the imports into an organization: one at a time on any instance. It is
// only tried, never waited for, so it can't be held across a transaction someone else waits on.
func bitbucketImportKey(orgID int64) string {
	return fmt.Sprintf("bitbucket_import_%d", orgID)
}

// ImportBitbucket plans the import of Bitbucket Data Center projects into the organization orgName as doerName, a site
// admin or an acting owner of the organization, and unless it is a dry run or the plan has a conflict, runs it. Every
// write goes through the normal services as the doer, and the first one happens only after the whole plan was checked.
func ImportBitbucket(ctx context.Context, doerName, orgName string, opts BitbucketImportOptions) (*BitbucketImportReport, error) {
	doer, err := user_model.GetUserByName(ctx, doerName)
	if err != nil {
		return nil, err
	}
	if !doer.IsActive || doer.ProhibitLogin {
		return nil, util.NewPermissionDeniedErrorf("%s can't sign in", doer.Name)
	}
	org, err := organization.GetOrgByName(ctx, orgName)
	if err != nil {
		return nil, err
	}
	if org.IsArchived {
		return nil, organization.ErrOrgArchived{Name: org.Name}
	}
	if !doer.IsAdmin {
		if owner, err := org.IsActingOwner(ctx, doer); err != nil {
			return nil, err
		} else if !owner {
			return nil, util.NewPermissionDeniedErrorf("%s is not an owner of %s", doer.Name, org.Name)
		}
	}
	// a command line run: every entry it causes names the account it runs as (data.task)
	ctx = audit_model.WithActor(ctx, &audit_model.Actor{
		Type: audit_model.ActorCLI, Credential: audit_model.Credential{Type: audit_model.CredentialCLI},
		Task: fmt.Sprintf("bitbucket_import:%s(%d)", doer.Name, doer.ID),
	})
	if opts.ImportUsers && !doer.IsAdmin {
		return nil, util.NewPermissionDeniedErrorf("--import-users needs a site administrator as the doer")
	}
	if !opts.DryRun && setting.GetMaintenance(ctx).ReadOnly() {
		return nil, util.NewPermissionDeniedErrorf("the instance is in maintenance mode")
	}
	server, err := parseBitbucketServer(opts.Server)
	if err != nil {
		return nil, err
	}
	if err := allowlist.IsMigrateURLAllowed(server.String(), doer); err != nil {
		return nil, err
	}
	keyExpiry, err := authz.ParseExpiryDate(opts.KeyExpiry)
	if err == nil && keyExpiry != 0 {
		err = authz.ValidateExpiry(setting.DeployKeyExpiry, keyExpiry)
	}
	if err != nil {
		return nil, util.NewInvalidArgumentErrorf("--key-expiry: %v", err)
	}

	if opts.RequestsPerSecond < 0 || math.IsNaN(opts.RequestsPerSecond) || math.IsInf(opts.RequestsPerSecond, 0) {
		return nil, util.NewInvalidArgumentErrorf("the requests per second must be a positive number")
	} else if opts.RequestsPerSecond == 0 {
		opts.RequestsPerSecond = BitbucketDefaultRequestsPerSecond
	}

	locked, held, release, err := globallock.TryLock(ctx, bitbucketImportKey(org.ID))
	defer release()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("%w: an import into %s is already running", util.ErrAlreadyExist, org.Name)
	}
	ctx = withBitbucketLimiter(held, opts.RequestsPerSecond)
	log.Info("Bitbucket import into %s by %s: %s", org.Name, doer.Name, opts) // String leaves the token out

	d := newBitbucketDataCenterDownloader(ctx, server, "", "", opts.Token)
	report, err := planBitbucketImport(ctx, d, org, opts, keyExpiry)
	if err != nil || report.Blocked || opts.DryRun {
		return report, err
	}
	applyBitbucketImport(ctx, doer, org, d, report, opts)
	return report, nil
}

// parseBitbucketServer accepts a plain http(s) base URL and returns it with a lower-case scheme and host.
func parseBitbucketServer(server string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(server, "/"))
	if err != nil {
		return nil, util.NewInvalidArgumentErrorf("invalid server URL")
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, util.NewInvalidArgumentErrorf("the server must be a plain http(s) URL")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}, nil
}

type bitbucketProject struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Public      bool   `json:"public"`
}

type bitbucketRepository struct {
	Slug     string              `json:"slug"`
	Links    bitbucketCloneLinks `json:"links"`
	Public   bool                `json:"public"`
	Archived bool                `json:"archived"`
	Origin   *struct {
		Slug    string `json:"slug"`
		Project struct {
			Key string `json:"key"`
		} `json:"project"`
	} `json:"origin"` // of a fork
}

// bitbucketProjectName turns a Bitbucket project name into a project name: lower case, every run of other characters
// than letters, digits, "_" and "." one "-"; the lower-case key if nothing usable is left.
func bitbucketProjectName(name, key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.') {
			b.WriteRune(r)
		} else if s := b.String(); s != "" && !strings.HasSuffix(s, "-") {
			b.WriteByte('-')
		}
	}
	if s := strings.Trim(b.String(), "-."); s != "" && repo_model.IsUsableGroupName(s) == nil {
		return s
	}
	return strings.ToLower(key)
}

// planBitbucketImport lists the projects and repositories to import and decides, without writing, what happens to
// each: created, reused (imported before into the same place) or a conflict, which blocks the whole import.
func planBitbucketImport(ctx context.Context, d *BitbucketDataCenterDownloader, org *organization.Organization, opts BitbucketImportOptions, keyExpiry timeutil.TimeStamp) (*BitbucketImportReport, error) {
	server := d.baseURL.String()
	keys, skipUnmapped, archive := opts.Projects, opts.SkipUnmapped, opts.ArchiveSource
	projects, err := callAPIPaged[bitbucketProject](d, "api/1.0/projects")
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, key := range keys {
		wanted[strings.ToUpper(key)] = false
	}
	slices.SortFunc(projects, func(a, b bitbucketProject) int { return strings.Compare(a.Key, b.Key) })

	report := &BitbucketImportReport{}
	var people *bitbucketPeople
	if opts.ImportUsers {
		if people, err = newBitbucketPeople(ctx, d, org, report, keyExpiry); errors.Is(err, errBitbucketDenied) {
			people = nil // reported: permissions go to existing users and groups only
		} else if err != nil {
			return nil, err
		}
	}
	conflict := func(item *BitbucketImportItem, reason string) {
		item.set(BitbucketConflict, reason)
		report.Blocked = true
	}
	names, filter := map[string]bool{}, len(wanted) > 0
	teams := map[string]*BitbucketImportItem{}
	for _, p := range projects {
		if _, ok := wanted[strings.ToUpper(p.Key)]; filter && !ok {
			continue
		}
		wanted[strings.ToUpper(p.Key)] = true
		item := &BitbucketImportItem{Kind: "project", Bitbucket: util.StripControl(p.Key), key: p.Key, description: util.StripControl(p.Description), public: p.Public, Status: BitbucketPlanned}
		report.Items = append(report.Items, item)
		if !repo_model.IsValidBitbucketName(p.Key) {
			conflict(item, "the project key isn't a plain name")
			continue
		}
		item.OldWeb = d.baseURL.JoinPath("projects", p.Key).String()

		origin, err := repo_model.GetBitbucketOriginByPath(ctx, server, strings.ToUpper(p.Key), "")
		if err != nil {
			return nil, err
		}
		if origin != nil {
			// imported before: reuse the project only where it was created
			group, err := repo_model.GetRepoGroupByID(ctx, org.ID, origin.GroupID)
			if origin.OwnerID != org.ID || errors.Is(err, repo_model.ErrRepoGroupNotExist) {
				conflict(item, "imported before into another organization or a deleted project")
				continue
			} else if err != nil {
				return nil, err
			}
			item.group, item.groupName = group, group.Name
			item.set(BitbucketReused, "")
		} else {
			item.groupName = bitbucketProjectName(p.Name, p.Key)
			if repo_model.IsUsableGroupName(item.groupName) != nil {
				conflict(item, "the project name isn't usable")
			} else if taken, err := repo_model.IsNameTaken(ctx, org.ID, 0, item.groupName); err != nil {
				return nil, err
			} else if onDisk, err := util.IsExist(repo_model.GroupPath(org.Name, item.groupName)); err != nil {
				return nil, err
			} else if taken || onDisk || names[item.groupName] {
				conflict(item, "the name is taken in the organization")
			}
		}
		names[item.groupName] = true
		item.Name = org.Name + "/" + item.groupName

		repos, err := callAPIPaged[bitbucketRepository](d, "api/1.0/projects/"+p.Key+"/repos")
		if err != nil {
			return nil, err
		}
		slices.SortFunc(repos, func(a, b bitbucketRepository) int { return strings.Compare(a.Slug, b.Slug) })
		for _, r := range repos {
			ritem := &BitbucketImportItem{Kind: "repository", Bitbucket: util.StripControl(p.Key + "/" + r.Slug), key: p.Key, slug: r.Slug, public: r.Public, Status: BitbucketPlanned}
			item.repos = append(item.repos, ritem)
			report.Items = append(report.Items, ritem)
			if !repo_model.IsValidBitbucketName(r.Slug) || repo_model.IsUsableRepoName(r.Slug) != nil {
				conflict(ritem, "the repository slug isn't a usable name")
				continue
			}
			ritem.Name = item.Name + "/" + r.Slug
			ritem.OldHTTP = d.cloneURL(p.Key, r.Slug)
			ritem.OldWeb = d.baseURL.JoinPath("projects", p.Key, "repos", r.Slug, "browse").String()
			ritem.OldSSH = fmt.Sprintf("ssh://git@%s:7999/%s/%s.git", d.baseURL.Hostname(), strings.ToLower(p.Key), r.Slug)
			for _, c := range r.Links.Clone {
				if c.Name == "ssh" {
					ritem.OldSSH = util.StripControl(c.Href) // display only
				}
			}
			if archive {
				planBitbucketArchive(report, ritem, r.Archived)
			}
			if r.Origin != nil && r.Origin.Project.Key != "" && r.Origin.Slug != "" {
				ritem.forkOf = r.Origin.Project.Key + "/" + r.Origin.Slug
			}
			if people != nil && opts.PullRequests {
				if err := people.participants(p.Key, r.Slug); err != nil {
					return nil, err
				}
			}

			origin, err := repo_model.GetBitbucketOriginByPath(ctx, server, strings.ToUpper(p.Key), strings.ToLower(r.Slug))
			if err != nil {
				return nil, err
			}
			if origin != nil {
				// imported before: reuse the repository only if it is still live where it was created
				repo, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, origin.RepoID)
				if err != nil && !repo_model.IsErrRepoNotExist(err) {
					return nil, err
				}
				if repo == nil || repo.IsTrashed() || repo.OwnerID != org.ID || item.group == nil || repo.GroupID != item.group.ID {
					conflict(ritem, "imported before, but since trashed, moved or transferred")
					continue
				}
				ritem.set(BitbucketReused, "")
				ritem.repo = repo
				ritem.NewHTTP, ritem.NewSSH, ritem.NewWeb = repo.CloneLink().HTTPS, repo.CloneLink().SSH, repo.HTMLURL()
				continue
			}
			cursor, err := repo_model.GetBitbucketImportCursor(ctx, server, strings.ToUpper(p.Key), strings.ToLower(r.Slug))
			if err != nil {
				return nil, err
			}
			if cursor != nil {
				if refused, err := planBitbucketResume(ctx, org, item.group, cursor, ritem); err != nil {
					return nil, err
				} else if refused != "" {
					conflict(ritem, refused)
					continue
				} else if ritem.repo != nil {
					ritem.set(BitbucketResumed, describeBitbucketCursor(cursor))
					continue
				}
			}
			if item.group != nil {
				if taken, err := repo_model.IsNameTaken(ctx, org.ID, item.group.ID, r.Slug); err != nil {
					return nil, err
				} else if onDisk, err := util.IsExist(repo_model.GroupRepoPath(org.Name, item.group.Name, r.Slug)); err != nil {
					return nil, err
				} else if taken || onDisk {
					conflict(ritem, "the name is taken in the project")
				}
			}
		}
		if item.Status != BitbucketConflict {
			if err := planBitbucketPermissions(ctx, d, org, report, item, keyExpiry, teams, skipUnmapped, people); err != nil {
				return nil, err
			}
		}
	}
	for _, key := range keys {
		if !wanted[strings.ToUpper(key)] {
			wanted[strings.ToUpper(key)] = true // listed once
			report.Items = append(report.Items, &BitbucketImportItem{Kind: "project", Bitbucket: util.StripControl(key), Status: BitbucketConflict, Reason: "not found on the server"})
			report.Blocked = true
		}
	}
	if err := planBitbucketForks(ctx, server, org, report); err != nil {
		return nil, err
	}
	if people != nil {
		if err := people.planKeys(); err != nil {
			return nil, err
		}
		// users, user groups and their keys come first, as they are applied first
		report.Items = append(people.items, report.Items...)
		report.people = people
	}
	return report, nil
}

// applyBitbucketImport creates the planned projects and repositories. A repository that fails is reported and the
// others go on; a later run resumes, because only an imported repository has an origin row.
func applyBitbucketImport(ctx context.Context, doer *user_model.User, org *organization.Organization, d *BitbucketDataCenterDownloader, report *BitbucketImportReport, opts BitbucketImportOptions) {
	server := d.baseURL.String()
	failure := func(item *BitbucketImportItem, err error) {
		msg := util.SanitizeCredentialURLs(err.Error())
		if opts.Token != "" {
			msg = strings.ReplaceAll(msg, opts.Token, "***")
		}
		item.set(BitbucketFailed, msg)
	}
	if report.people != nil {
		report.people.apply(ctx, failure)
	}
	for _, item := range report.Items {
		if item.Kind != "project" || item.Status == BitbucketConflict {
			continue
		}
		if item.Status == BitbucketPlanned {
			group, err := repo_model.CreateRepoGroup(ctx, org.AsUser(), item.groupName, item.description)
			if err != nil {
				failure(item, err)
			} else if err := repo_model.InsertBitbucketOrigin(context.WithoutCancel(ctx), &repo_model.BitbucketOrigin{OwnerID: org.ID, GroupID: group.ID, ProjectKey: strings.ToUpper(item.key), Server: server}); err != nil {
				failure(item, fmt.Errorf("the project was created, but recording its origin failed: delete it and rerun: %w", err))
			} else {
				item.group = group
				item.set(BitbucketCreated, "")
			}
		}
		for _, ritem := range item.repos {
			if ritem.Status == BitbucketReused && ctx.Err() == nil {
				// first, so a pull request merged in Bitbucket finds its merge commit
				if refs, deleted, err := refreshBitbucketRefs(ctx, doer, ritem.repo, ritem.OldHTTP, opts.Token); err != nil {
					item := &BitbucketImportItem{Kind: "refs", Bitbucket: ritem.Bitbucket, Name: ritem.Name}
					failure(item, fmt.Errorf("%w; run the import again", err))
					report.Items = append(report.Items, item)
				} else {
					addBitbucketRefsReport(report, ritem, refs, deleted)
				}
			}
			if ritem.Status == BitbucketReused && opts.PullRequests && ctx.Err() == nil {
				if err := importBitbucketDelta(ctx, doer, d, report, ritem, opts.Token); err != nil {
					delta := &BitbucketImportItem{Kind: "pull_requests", Bitbucket: ritem.Bitbucket, Name: ritem.Name}
					failure(delta, fmt.Errorf("%w; run the import again to read the rest", err))
					report.Items = append(report.Items, delta)
				}
			}
			if ritem.Status != BitbucketPlanned && ritem.Status != BitbucketResumed {
				continue
			}
			if ctx.Err() != nil {
				ritem.set(BitbucketFailed, "the import was cancelled")
			} else if item.Status == BitbucketFailed {
				ritem.set(BitbucketFailed, "its project was not created")
			} else {
				importBitbucketRepository(ctx, doer, org, d, report, item.group, ritem, opts, failure)
			}
			if ritem.Status == BitbucketFailed {
				ritem.repo = nil // its permissions and rules wait for the run that completes it
			}
		}
		applyBitbucketPermissions(ctx, doer, org, item, failure)
		if opts.ArchiveSource && ctx.Err() == nil {
			archiveBitbucketRepositories(d, item)
		}
	}
	applyBitbucketForks(ctx, report, failure)
}
