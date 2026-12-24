// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	asymkey_model "forgejo.org/models/asymkey"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/modules/validation"
	"forgejo.org/services/authz"
	"forgejo.org/services/usergroup"
)

// bitbucketPeople plans the users, user groups, group memberships and user SSH keys of an import with --import-users,
// from Bitbucket's admin API: the users who hold a permission on the imported projects and repositories, the members
// of the groups that hold one, and the authors, reviewers and participants of the imported pull requests.
type bitbucketPeople struct {
	ctx       context.Context
	d         *BitbucketDataCenterDownloader
	report    *BitbucketImportReport
	keyExpiry timeutil.TimeStamp
	org       *organization.Organization
	directory map[string]bitbucketAccount     // every Bitbucket user, by lower-case name
	emails    map[string]int                  // how many Bitbucket users have each lower-case email address
	users     map[string]*BitbucketImportItem // by lower-case Bitbucket name
	groups    map[string]*BitbucketImportItem // by Bitbucket group name
	keys      map[string]*BitbucketImportItem // planned user keys by content
	items     []*BitbucketImportItem          // users, user groups, members and keys, in the order they were found
}

// bitbucketNoAdmin is why a part of Bitbucket's admin API (users, group members, user SSH keys) is skipped: the token
// was refused there. The import goes on without it.
const bitbucketNoAdmin = "the token has no admin rights in Bitbucket"

// bitbucketDirectoryUnavailable is the report item of an import with --import-users whose token can't read Bitbucket's
// admin API: users, groups and their SSH keys are skipped, and permissions only go to existing users and groups.
func bitbucketDirectoryUnavailable(reason string) *BitbucketImportItem {
	return &BitbucketImportItem{Kind: "user", Bitbucket: "users, groups and SSH keys", Status: BitbucketSkipped, Reason: reason}
}

// newBitbucketPeople loads Bitbucket's user directory. Without admin rights in Bitbucket it adds a skipped item to the
// report and returns errBitbucketDenied.
func newBitbucketPeople(ctx context.Context, d *BitbucketDataCenterDownloader, org *organization.Organization, report *BitbucketImportReport, keyExpiry timeutil.TimeStamp) (*bitbucketPeople, error) {
	accounts, err := callAPIPaged[bitbucketAccount](d, "api/1.0/admin/users")
	if errors.Is(err, errBitbucketDenied) || errors.Is(err, errBitbucketNotFound) {
		report.Items = append(report.Items, bitbucketDirectoryUnavailable(bitbucketNoAdmin))
		return nil, errBitbucketDenied
	} else if err != nil {
		return nil, err
	}
	p := &bitbucketPeople{
		ctx: ctx, d: d, org: org, report: report, keyExpiry: keyExpiry, directory: make(map[string]bitbucketAccount, len(accounts)), emails: map[string]int{},
		users: map[string]*BitbucketImportItem{}, groups: map[string]*BitbucketImportItem{}, keys: map[string]*BitbucketImportItem{},
	}
	for _, a := range accounts {
		p.directory[strings.ToLower(a.Name)] = a
		if a.EmailAddress != "" {
			p.emails[strings.ToLower(a.EmailAddress)]++
		}
	}
	return p, nil
}

// merged is the account with the directory's details, which an admin token always sees in full.
func (p *bitbucketPeople) merged(bu bitbucketAccount) bitbucketAccount {
	if a, ok := p.directory[strings.ToLower(bu.Name)]; ok {
		return a
	}
	return bu
}

// bitbucketCreatedEarlier is how a user created by an earlier --import-users run matches: by its bitbucket_import_user
// row (its address is unactivated, so it never matches by address).
const bitbucketCreatedEarlier = "created by an earlier import"

// findBitbucketUser finds the gitdepo user of a Bitbucket account for --import-users: the owner of its email address
// (an activated address of an active individual allowed to sign in), else, only when Bitbucket has no email for it,
// the user of its name; it also says how it matched. Otherwise it returns a bitbucketUnmatched reason code:
// "no_user" means the account can be created.
func findBitbucketUser(ctx context.Context, a bitbucketAccount) (*user_model.User, string, error) {
	usable := func(u *user_model.User) error {
		switch {
		case !u.IsIndividual():
			return bitbucketUnmatched("name_taken")
		case !u.IsActive || u.ProhibitLogin:
			return bitbucketUnmatched("inactive")
		}
		return nil
	}
	if a.EmailAddress != "" {
		email, err := user_model.GetEmailAddressByEmail(ctx, a.EmailAddress)
		if err == nil {
			u, err := user_model.GetUserByID(ctx, email.UID)
			if err != nil {
				return nil, "", err
			}
			if err := usable(u); err != nil {
				return nil, "", err
			}
			if !email.IsActivated {
				return nil, "", bitbucketUnmatched("email_not_activated")
			}
			return u, "matched by email", nil
		} else if !user_model.IsErrEmailAddressNotExist(err) {
			return nil, "", err
		}
		// nobody has the address: the name must be free, it is never taken over by name alone
		if taken, err := user_model.IsUserExist(ctx, 0, a.Name); err != nil {
			return nil, "", err
		} else if taken {
			return nil, "", bitbucketUnmatched("name_taken")
		}
		return nil, "", bitbucketUnmatched("no_user")
	}
	u, err := user_model.GetUserByName(ctx, a.Name)
	if user_model.IsErrUserNotExist(err) {
		return nil, "", bitbucketUnmatched("no_user")
	} else if err != nil {
		return nil, "", err
	}
	if err := usable(u); err != nil {
		return nil, "", err
	}
	return u, "matched by name: no email in Bitbucket", nil
}

func (p *bitbucketPeople) add(item *BitbucketImportItem, status, reason string) *BitbucketImportItem {
	item.set(status, reason)
	if status == BitbucketConflict {
		p.report.Blocked = true
	}
	p.items = append(p.items, item)
	return item
}

// classify decides what --import-users does with a Bitbucket account: the gitdepo user it matched and how, or why it
// is skipped; neither means the user can be created.
func (p *bitbucketPeople) classify(a bitbucketAccount) (u *user_model.User, how, skip string, err error) {
	switch {
	case !a.Active:
		return nil, "", "bb_inactive", nil
	case a.Type == "SERVICE":
		return nil, "", "unmapped: a service account", nil
	}
	if u, merged, err := user_model.GetBitbucketImportedUser(p.ctx, p.d.baseURL.String(), a.ID); err != nil && !user_model.IsErrUserNotExist(err) {
		return nil, "", "", err
	} else if err == nil && merged {
		if !u.IsActive || u.ProhibitLogin {
			return nil, "", "inactive", nil
		}
		return u, "a placeholder was merged into it", "", nil // an existing user: its keys are never changed
	} else if err == nil {
		if placeholder, err := isBitbucketPlaceholder(p.ctx, u); err != nil {
			return nil, "", "", err
		} else if placeholder {
			return u, bitbucketCreatedEarlier, "", nil
		}
		if !u.IsActive || u.ProhibitLogin {
			return nil, "", "inactive", nil
		}
		return u, bitbucketCreatedEarlier, "", nil // a placeholder activated since
	}
	if a.EmailAddress != "" && p.emails[strings.ToLower(a.EmailAddress)] > 1 {
		return nil, "", "email_shared", nil
	}
	u, how, err = findBitbucketUser(p.ctx, a)
	if unmatched, ok := errors.AsType[bitbucketUnmatched](err); ok && unmatched != "no_user" {
		return nil, "", string(unmatched), nil
	} else if !ok && err != nil {
		return nil, "", "", err
	}
	if u != nil {
		return u, how, "", nil
	}
	switch {
	case a.EmailAddress == "":
		return nil, "", "no email address in Bitbucket", nil
	case user_model.IsUsableUsername(a.Name) != nil:
		return nil, "", "the name isn't a usable login", nil
	case validation.ValidateEmailForAdmin(a.EmailAddress) != nil:
		return nil, "", "the email address is refused", nil
	}
	if ok, _, err := user_model.CanClaimUsername(p.ctx, a.Name, 0); err != nil {
		return nil, "", "", err
	} else if !ok {
		return nil, "", "the name was released by a rename and can't be claimed yet", nil
	}
	return nil, "", "", nil
}

// account plans the gitdepo user of a Bitbucket account once: matched (reused), created (planned) or skipped.
func (p *bitbucketPeople) account(bu bitbucketAccount) (*BitbucketImportItem, error) {
	a := p.merged(bu)
	if item, ok := p.users[strings.ToLower(a.Name)]; ok {
		return item, nil
	}
	item := &BitbucketImportItem{Kind: "user", Bitbucket: util.StripControl(a.Name)}
	p.users[strings.ToLower(a.Name)] = item
	u, how, skip, err := p.classify(a)
	switch {
	case err != nil:
		return nil, err
	case skip != "":
		return p.add(item, BitbucketSkipped, skip), nil
	case u != nil:
		item.Name, item.user = u.Name, u
		return p.add(item, BitbucketReused, how), nil
	}
	item.Name, item.email, item.account, item.description = a.Name, a.EmailAddress, a, util.TruncateRunes(strings.TrimSpace(util.StripControl(a.DisplayName)), 255)
	for _, other := range p.users {
		if other != item && other.Status == BitbucketPlanned && strings.EqualFold(other.email, item.email) {
			return p.add(item, BitbucketSkipped, "another Bitbucket user has the same email address"), nil
		}
	}
	return p.add(item, BitbucketPlanned, bitbucketPlaceholderReason), nil
}

// participants adds the authors, reviewers and participants of a repository's pull requests.
func (p *bitbucketPeople) participants(key, slug string) error {
	type user struct {
		User bitbucketAccount `json:"user"`
	}
	prs, err := callAPIPaged[struct {
		Author       user   `json:"author"`
		Reviewers    []user `json:"reviewers"`
		Participants []user `json:"participants"`
	}](p.d, "api/1.0/projects/"+key+"/repos/"+slug+"/pull-requests", url.Values{"state": {"ALL"}})
	if errors.Is(err, errBitbucketNotFound) || errors.Is(err, errBitbucketDenied) {
		return nil
	} else if err != nil {
		return err
	}
	for _, pr := range prs {
		for _, u := range append(append([]user{pr.Author}, pr.Reviewers...), pr.Participants...) {
			if u.User.Name == "" {
				continue
			}
			if _, err := p.account(u.User); err != nil {
				return err
			}
		}
	}
	return nil
}

// validUserGroupName is the name rule of a user group (the API's AlphaDashDot, at most 255 bytes).
var validUserGroupName = regexp.MustCompile(`^[\w.-]{1,255}$`)

// group plans the user group of a Bitbucket group once (reused when one of exactly that name exists, else created),
// and the memberships of its Bitbucket members. A group that gives its members a site role (site or organization
// admin, auditor, organization creation) or is linked to teams of other organizations gets no members from an import.
func (p *bitbucketPeople) group(name string) (*BitbucketImportItem, error) {
	if item, ok := p.groups[name]; ok {
		return item, nil
	}
	item := &BitbucketImportItem{Kind: "user_group", Bitbucket: util.StripControl(name), Name: util.StripControl(name)}
	p.groups[name] = item
	group, err := organization.GetUserGroupByName(p.ctx, name)
	if organization.IsErrUserGroupNotExist(err) {
		if !validUserGroupName.MatchString(name) {
			return p.add(item, BitbucketSkipped, "the name isn't a usable user group name"), nil
		}
		p.add(item, BitbucketPlanned, "")
	} else if err != nil {
		return nil, err
	} else if group.Name != name {
		return p.add(item, BitbucketSkipped, "a user group of another case exists"), nil
	} else {
		item.userGroup = group
		p.add(item, BitbucketReused, "")
		if group.GrantsSiteAdmin || group.GrantsOrgAdmin || group.GrantsAuditor || group.GrantsCreateOrganization {
			item.Reason = "members not imported: the user group gives a site role"
			return item, nil
		}
		links, err := organization.GetUserGroupTeams(p.ctx, group.ID)
		if err != nil {
			return nil, err
		}
		for _, l := range links {
			if l.Team.OrgID != p.org.ID {
				item.Reason = "members not imported: the user group is used elsewhere"
				return item, nil
			}
		}
	}

	members, err := callAPIPaged[bitbucketAccount](p.d, "api/1.0/admin/groups/more-members", url.Values{"context": {name}})
	if errors.Is(err, errBitbucketDenied) {
		item.Reason = "members not imported: " + bitbucketNoAdmin
		return item, nil
	} else if err != nil && !errors.Is(err, errBitbucketNotFound) {
		return nil, err
	}
	for _, m := range members {
		account, err := p.account(m)
		if err != nil {
			return nil, err
		}
		member := &BitbucketImportItem{
			Kind: "group_member", Bitbucket: util.StripControl(name + ": " + m.Name), Name: account.Name, Target: item.Name,
			bitbucketPermission: bitbucketPermission{parent: item, dep: account},
		}
		switch {
		case account.user == nil && account.Status != BitbucketPlanned:
			p.add(member, BitbucketSkipped, account.Reason)
		case account.user != nil && group != nil:
			if isMember, err := organization.IsUserGroupMember(p.ctx, group.ID, account.user.ID); err != nil {
				return nil, err
			} else if isMember {
				p.add(member, BitbucketReused, "")
			} else {
				p.add(member, BitbucketPlanned, "")
			}
		default:
			p.add(member, BitbucketPlanned, "")
		}
	}
	return item, nil
}

type bitbucketSSHKey struct {
	ID          int64  `json:"id"`
	Text        string `json:"text"`
	Label       string `json:"label"`
	CreatedDate int64  `json:"createdDate"` // milliseconds
	ExpiryDays  int64  `json:"expiryDays"`
}

// planKeys plans the SSH keys of the users an import creates (in this run or an earlier one), through the native key
// checks; a key another user or a deploy key already holds is skipped. The keys of an existing user are reported and
// never added: Bitbucket doesn't verify email addresses, so a match by email doesn't prove whose keys they are.
func (p *bitbucketPeople) planKeys() error {
	for _, account := range p.items {
		if account.Kind != "user" || (account.user == nil && account.Status != BitbucketPlanned) {
			continue
		}
		existing := account.Status == BitbucketReused && account.Reason != bitbucketCreatedEarlier
		name := account.Bitbucket
		if a, ok := p.directory[strings.ToLower(name)]; ok && a.Slug != "" {
			name = a.Slug
		}
		keys, err := callAPIPaged[bitbucketSSHKey](p.d, "ssh/1.0/keys", url.Values{"user": {name}})
		if errors.Is(err, errBitbucketDenied) {
			// one refusal stands for every user: the token can't read user keys
			p.add(&BitbucketImportItem{Kind: "ssh_key", Bitbucket: "user SSH keys"}, BitbucketSkipped, bitbucketNoAdmin)
			return nil
		} else if errors.Is(err, errBitbucketNotFound) {
			continue
		} else if err != nil {
			return err
		}
		for _, k := range keys {
			if existing {
				p.add(&BitbucketImportItem{Kind: "ssh_key", Bitbucket: util.StripControl(fmt.Sprintf("%s key %d", account.Bitbucket, k.ID)), Target: account.Name},
					BitbucketSkipped, "existing user: keys not changed")
				continue
			}
			if err := p.planKey(account, k); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *bitbucketPeople) planKey(account *BitbucketImportItem, k bitbucketSSHKey) error {
	item := &BitbucketImportItem{Kind: "ssh_key", Bitbucket: util.StripControl(fmt.Sprintf("%s key %d", account.Bitbucket, k.ID)), Target: account.Name, bitbucketPermission: bitbucketPermission{dep: account}}
	item.Name = strings.TrimSpace(util.StripControl(k.Label))
	if item.Name == "" {
		item.Name = fmt.Sprintf("bitbucket-%d", k.ID)
	}
	if setting.SSH.Disabled {
		p.add(item, BitbucketSkipped, "SSH is disabled")
		return nil
	}
	var err error
	if item.content, err = asymkey_model.CheckPublicKeyString(k.Text); err != nil {
		p.add(item, BitbucketSkipped, "not a valid public key")
		return nil
	}
	if other, ok := p.keys[item.content]; ok {
		if other.dep == account {
			p.add(item, BitbucketSkipped, "listed twice")
		} else {
			p.add(item, BitbucketSkipped, "belongs to another user")
		}
		return nil
	}
	p.keys[item.content] = item
	key, err := asymkey_model.SearchPublicKeyByContentExact(p.ctx, item.content)
	switch {
	case asymkey_model.IsErrKeyNotExist(err):
		return p.planNewKey(item, k)
	case err != nil:
		return err
	case key.Type == asymkey_model.KeyTypeDeploy:
		p.add(item, BitbucketSkipped, "used as a deploy key")
	case account.user == nil || key.OwnerID != account.user.ID:
		p.add(item, BitbucketSkipped, "belongs to another user")
	default:
		p.add(item, BitbucketReused, "")
	}
	return nil
}

// planNewKey plans a key gitdepo doesn't have, with the earliest of the Bitbucket expiry, the policy's maximum and
// --key-expiry.
func (p *bitbucketPeople) planNewKey(item *BitbucketImportItem, k bitbucketSSHKey) error {
	var bitbucket timeutil.TimeStamp
	if k.CreatedDate > 0 && k.ExpiryDays > 0 {
		bitbucket = timeutil.TimeStamp(k.CreatedDate/1000 + k.ExpiryDays*86400)
		if bitbucket <= timeutil.TimeStampNow() {
			p.add(item, BitbucketSkipped, "expired in Bitbucket")
			return nil
		}
	}
	item.expires = bitbucketKeyExpiry(bitbucket, authz.MaxExpiry(setting.SSHKeyExpiry), p.keyExpiry)
	if err := authz.ValidateExpiry(setting.SSHKeyExpiry, item.expires); err != nil {
		reason := err.Error()
		if item.expires == 0 {
			reason = "no expiry: pass --key-expiry"
		}
		p.add(item, BitbucketConflict, reason)
		return nil
	}
	if item.expires != 0 {
		item.Expires = item.expires.FormatDate()
	}
	p.add(item, BitbucketPlanned, "")
	return nil
}

// apply creates the planned users, then the user groups and memberships, then the keys. Each item is applied on its
// own: one that fails is reported and the others go on.
func (p *bitbucketPeople) apply(ctx context.Context, failure func(*BitbucketImportItem, error)) {
	for _, kind := range []string{"user", "user_group", "group_member", "ssh_key"} {
		for _, item := range p.items {
			if item.Kind != kind || item.Status != BitbucketPlanned {
				continue
			}
			if ctx.Err() != nil {
				item.set(BitbucketFailed, "the import was cancelled")
				continue
			}
			if dep := item.dep; dep != nil && dep.user == nil {
				item.set(BitbucketSkipped, "its user was not created")
				continue
			}
			var err error
			status := BitbucketCreated
			switch kind {
			case "user":
				// a disabled placeholder: nobody signs in as it until an admin activates it or merges it into the
				// person's account; the address is Bitbucket's, never verified, so it stays unactivated
				u := &user_model.User{Name: item.Name, Email: item.email, FullName: item.description, ProhibitLogin: true}
				if err = db.WithTx(ctx, func(ctx context.Context) error {
					if err := user_model.AdminCreateUser(ctx, u, &user_model.CreateUserOverwriteOptions{IsActive: optional.Some(false)}); err != nil {
						return err
					}
					if _, err := db.GetEngine(ctx).Where("uid = ?", u.ID).Cols("is_activated").Update(&user_model.EmailAddress{IsActivated: false}); err != nil {
						return err
					}
					// the provenance that lets a later run keep this user's keys in step
					if item.account.ID <= 0 {
						return nil
					}
					return db.Insert(ctx, &user_model.BitbucketImportUser{Server: p.d.baseURL.String(), BitbucketID: item.account.ID, Slug: item.account.Slug, UserID: u.ID})
				}); err == nil {
					item.user = u
					log.Info("Bitbucket import: created the disabled placeholder %s", u.Name)
				}
			case "user_group":
				group := &organization.UserGroup{Name: item.Name, Description: "Imported from Bitbucket"}
				if err = usergroup.CreateGroup(ctx, group); err == nil {
					item.userGroup = group
				}
			case "group_member":
				if item.parent.userGroup == nil {
					item.set(BitbucketSkipped, "its user group was not created")
					continue
				}
				if err = usergroup.AddMember(ctx, item.parent.userGroup, item.dep.user); errors.Is(err, usergroup.ErrAlreadyMember) {
					status, err = BitbucketReused, nil
				}
			case "ssh_key":
				_, err = asymkey_model.AddPublicKey(ctx, item.dep.user.ID, item.Name, item.content, 0, item.expires)
				switch {
				case asymkey_model.IsErrKeyAlreadyExist(err):
					status, err, item.Reason = BitbucketSkipped, nil, "belongs to another user"
				case asymkey_model.IsErrKeyNameAlreadyUsed(err):
					status, err, item.Reason = BitbucketSkipped, nil, "the name is used"
				}
			}
			if err != nil {
				failure(item, err)
				continue
			}
			item.Status = status
		}
	}
}

// matchUser finds the gitdepo user of a Bitbucket user named in a branch permission or default reviewer condition: an
// existing user only, as --import-users decides for it (or would), else as matchBitbucketUser.
func (p *bitbucketPlanner) matchUser(bu bitbucketAccount) (*user_model.User, error) {
	if p.people == nil {
		return matchBitbucketUser(p.ctx, bu)
	}
	a := p.people.merged(bu)
	if item, ok := p.people.users[strings.ToLower(a.Name)]; ok {
		switch {
		case item.user != nil:
			return item.user, nil
		case item.Status == BitbucketPlanned:
			return nil, bitbucketUnmatched("created by this run")
		default:
			return nil, bitbucketUnmatched(item.Reason)
		}
	}
	u, _, skip, err := p.people.classify(a)
	switch {
	case err != nil:
		return nil, err
	case skip != "":
		return nil, bitbucketUnmatched(skip)
	case u == nil:
		return nil, bitbucketUnmatched("no_user")
	}
	return u, nil
}

// planAccessTokens reports the HTTP access tokens of a project or repository: never copied.
func (p *bitbucketPlanner) planAccessTokens(owner *BitbucketImportItem, path string) error {
	tokens, err := callAPIPaged[struct {
		Name string `json:"name"`
	}](p.d, "access-tokens/1.0/"+path)
	if errors.Is(err, errBitbucketNotFound) || errors.Is(err, errBitbucketDenied) {
		return nil
	} else if err != nil {
		return err
	}
	for _, t := range tokens {
		p.add(&BitbucketImportItem{Kind: "access_token", Bitbucket: util.StripControl(owner.Bitbucket + " token " + t.Name), Target: owner.Name},
			BitbucketSkipped, "unmapped: access tokens are never copied, create gitdepo tokens instead")
	}
	return nil
}

// planBitbucketForks plans the fork link of every imported repository whose Bitbucket origin is imported too, in this
// run or an earlier one.
func planBitbucketForks(ctx context.Context, server string, org *organization.Organization, report *BitbucketImportReport) error {
	byPath := map[string]*BitbucketImportItem{}
	var forks []*BitbucketImportItem
	for _, item := range report.Items {
		if item.Kind != "repository" {
			continue
		}
		byPath[strings.ToUpper(item.key)+"/"+strings.ToLower(item.slug)] = item
		if item.forkOf != "" {
			forks = append(forks, item)
		}
	}
	for _, ritem := range forks {
		item := &BitbucketImportItem{Kind: "fork", Bitbucket: util.StripControl(ritem.Bitbucket + " forked from " + ritem.forkOf), Name: ritem.Name, bitbucketPermission: bitbucketPermission{parent: ritem}}
		report.Items = append(report.Items, item)
		key, slug, _ := strings.Cut(ritem.forkOf, "/")
		origin := byPath[strings.ToUpper(key)+"/"+strings.ToLower(slug)]
		if origin == nil {
			row, err := repo_model.GetBitbucketOriginByPath(ctx, server, strings.ToUpper(key), strings.ToLower(slug))
			if err != nil {
				return err
			}
			if row != nil {
				repo, err := repo_model.GetRepositoryByID(ctx, row.RepoID)
				if err != nil && !repo_model.IsErrRepoNotExist(err) {
					return err
				}
				if repo != nil && repo.OwnerID == org.ID {
					origin = &BitbucketImportItem{Name: repo.FullName(), repo: repo}
				}
			}
		}
		if origin == nil || origin.Status == BitbucketConflict {
			item.set(BitbucketSkipped, "its origin isn't imported: the heads of its pull requests come from the target repositories")
			continue
		}
		item.Target, item.dep = origin.Name, origin
		if ritem.repo != nil && origin.repo != nil && !ritem.repo.IsPrivate && origin.repo.IsPrivate {
			item.set(BitbucketSkipped, bitbucketPublicForkOfPrivate)
			continue
		}
		if ritem.repo != nil && origin.repo != nil && ritem.repo.IsFork {
			if ritem.repo.ForkID == origin.repo.ID {
				item.set(BitbucketReused, "")
			} else {
				item.set(BitbucketSkipped, "already a fork of another repository")
			}
			continue
		}
		item.set(BitbucketPlanned, "")
	}
	return nil
}

// applyBitbucketForks records the planned fork links once both repositories are imported.
func applyBitbucketForks(ctx context.Context, report *BitbucketImportReport, failure func(*BitbucketImportItem, error)) {
	for _, item := range report.Items {
		if item.Kind != "fork" || item.Status != BitbucketPlanned {
			continue
		}
		if item.parent.repo == nil || item.dep.repo == nil {
			item.set(BitbucketSkipped, "a repository of it was not imported")
			continue
		}
		status, reason, err := linkBitbucketFork(ctx, item.parent.repo, item.dep.repo)
		if err != nil {
			failure(item, err)
			continue
		}
		item.set(status, reason)
	}
}

// bitbucketPublicForkOfPrivate is why a public repository isn't linked as a fork of a private one: a fork link shows
// the origin on the fork's page.
const bitbucketPublicForkOfPrivate = "the fork is public and its origin is private"

// linkBitbucketFork makes the repository a fork of origin, unless it is a fork already, its owner has a fork of origin
// (one fork per owner, as a fork made in gitdepo) or it is public while origin is private.
func linkBitbucketFork(ctx context.Context, fork, origin *repo_model.Repository) (status, reason string, err error) {
	err = db.WithTx(ctx, func(ctx context.Context) error {
		repo, err := repo_model.GetRepositoryByID(ctx, fork.ID)
		if err != nil {
			return err
		}
		originNow, err := repo_model.GetRepositoryByID(ctx, origin.ID)
		if err != nil {
			return err
		}
		switch {
		case !repo.IsPrivate && originNow.IsPrivate && !(repo.IsFork && repo.ForkID == origin.ID):
			status, reason = BitbucketSkipped, bitbucketPublicForkOfPrivate
		case repo.IsFork && repo.ForkID == origin.ID:
			status = BitbucketReused
		case repo.IsFork:
			status, reason = BitbucketSkipped, "already a fork of another repository"
		case repo_model.HasForkedRepo(ctx, repo.OwnerID, origin.ID):
			status, reason = BitbucketSkipped, "the organization has another fork of it"
		default:
			repo.IsFork, repo.ForkID = true, origin.ID
			if err := repo_model.IncrementRepoForkNum(ctx, origin.ID); err != nil {
				return err
			}
			if err := repo_module.UpdateRepository(ctx, repo, false); err != nil {
				return err
			}
			*fork, status = *repo, BitbucketCreated
		}
		return nil
	})
	return status, reason, err
}
