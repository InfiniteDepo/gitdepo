// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"fmt"
	"slices"
	"strings"

	"forgejo.org/models/perm"
)

// AccessTokenScopeCategory represents the scope category for an access token
type AccessTokenScopeCategory int

const (
	AccessTokenScopeCategoryActivityPub = iota
	AccessTokenScopeCategoryAdmin
	AccessTokenScopeCategoryMisc // WARN: this is now just a placeholder, don't remove it which will change the following values
	AccessTokenScopeCategoryNotification
	AccessTokenScopeCategoryOrganization
	AccessTokenScopeCategoryPackage
	AccessTokenScopeCategoryIssue
	AccessTokenScopeCategoryRepository
	AccessTokenScopeCategoryUser
)

// AllAccessTokenScopeCategories contains all access token scope categories
var AllAccessTokenScopeCategories = []AccessTokenScopeCategory{
	AccessTokenScopeCategoryActivityPub,
	AccessTokenScopeCategoryAdmin,
	AccessTokenScopeCategoryMisc,
	AccessTokenScopeCategoryNotification,
	AccessTokenScopeCategoryOrganization,
	AccessTokenScopeCategoryPackage,
	AccessTokenScopeCategoryIssue,
	AccessTokenScopeCategoryRepository,
	AccessTokenScopeCategoryUser,
}

// AccessTokenScopeLevel represents the access levels without a given scope category
type AccessTokenScopeLevel int

const (
	NoAccess AccessTokenScopeLevel = iota
	Read
	Write
	// Manage is the third level of a fine-grained scope (see AccessTokenScopeResource); it includes write.
	Manage
)

// AccessTokenScope represents the scope for an access token.
type AccessTokenScope string

// for all categories, write implies read
const (
	AccessTokenScopeAll        AccessTokenScope = "all"
	AccessTokenScopePublicOnly AccessTokenScope = "public-only" // limited to public orgs/repos

	AccessTokenScopeReadActivityPub  AccessTokenScope = "read:activitypub"
	AccessTokenScopeWriteActivityPub AccessTokenScope = "write:activitypub"

	AccessTokenScopeReadAdmin  AccessTokenScope = "read:admin"
	AccessTokenScopeWriteAdmin AccessTokenScope = "write:admin"

	AccessTokenScopeReadMisc  AccessTokenScope = "read:misc"
	AccessTokenScopeWriteMisc AccessTokenScope = "write:misc"

	AccessTokenScopeReadNotification  AccessTokenScope = "read:notification"
	AccessTokenScopeWriteNotification AccessTokenScope = "write:notification"

	AccessTokenScopeReadOrganization  AccessTokenScope = "read:organization"
	AccessTokenScopeWriteOrganization AccessTokenScope = "write:organization"

	AccessTokenScopeReadPackage  AccessTokenScope = "read:package"
	AccessTokenScopeWritePackage AccessTokenScope = "write:package"

	AccessTokenScopeReadIssue  AccessTokenScope = "read:issue"
	AccessTokenScopeWriteIssue AccessTokenScope = "write:issue"

	AccessTokenScopeReadRepository  AccessTokenScope = "read:repository"
	AccessTokenScopeWriteRepository AccessTokenScope = "write:repository"

	AccessTokenScopeReadUser  AccessTokenScope = "read:user"
	AccessTokenScopeWriteUser AccessTokenScope = "write:user"

	// Fine-grained scopes are <resource>:<level> (see AccessTokenScopeResource); manage includes write, write
	// includes read, and every one is part of the read or write scope of its category.
	AccessTokenScopeCodeRead   AccessTokenScope = "code:read"
	AccessTokenScopeCodeWrite  AccessTokenScope = "code:write"
	AccessTokenScopeCodeManage AccessTokenScope = "code:manage"

	AccessTokenScopePullRequestRead   AccessTokenScope = "pull_request:read"
	AccessTokenScopePullRequestWrite  AccessTokenScope = "pull_request:write"
	AccessTokenScopePullRequestManage AccessTokenScope = "pull_request:manage"

	AccessTokenScopeCommitStatusRead  AccessTokenScope = "commit_status:read"
	AccessTokenScopeCommitStatusWrite AccessTokenScope = "commit_status:write"

	AccessTokenScopeReleaseRead   AccessTokenScope = "release:read"
	AccessTokenScopeReleaseWrite  AccessTokenScope = "release:write"
	AccessTokenScopeReleaseManage AccessTokenScope = "release:manage"

	AccessTokenScopeWikiRead   AccessTokenScope = "wiki:read"
	AccessTokenScopeWikiWrite  AccessTokenScope = "wiki:write"
	AccessTokenScopeWikiManage AccessTokenScope = "wiki:manage"

	AccessTokenScopeActionsRunRead   AccessTokenScope = "actions_run:read"
	AccessTokenScopeActionsRunWrite  AccessTokenScope = "actions_run:write"
	AccessTokenScopeActionsRunManage AccessTokenScope = "actions_run:manage"

	AccessTokenScopeIssueRead   AccessTokenScope = "issue:read"
	AccessTokenScopeIssueWrite  AccessTokenScope = "issue:write"
	AccessTokenScopeIssueManage AccessTokenScope = "issue:manage"

	AccessTokenScopePackageRead   AccessTokenScope = "package:read"
	AccessTokenScopePackageWrite  AccessTokenScope = "package:write"
	AccessTokenScopePackageManage AccessTokenScope = "package:manage"
)

// AccessTokenScopeResource is the resource of a fine-grained scope. Each belongs to one category, whose read scope
// implies its read level and whose write scope implies its highest level, so a fine-grained scope never grants more
// than the category scope it is part of.
type AccessTokenScopeResource struct {
	Name     string
	Category AccessTokenScopeCategory
	// Levels are the scopes of the resource, lowest first.
	Levels []AccessTokenScope
}

// AccessTokenScopeResources are the fine-grained resources, in the order the token form offers them.
var AccessTokenScopeResources = []AccessTokenScopeResource{
	{"code", AccessTokenScopeCategoryRepository, []AccessTokenScope{AccessTokenScopeCodeRead, AccessTokenScopeCodeWrite, AccessTokenScopeCodeManage}},
	{"pull_request", AccessTokenScopeCategoryRepository, []AccessTokenScope{AccessTokenScopePullRequestRead, AccessTokenScopePullRequestWrite, AccessTokenScopePullRequestManage}},
	{"commit_status", AccessTokenScopeCategoryRepository, []AccessTokenScope{AccessTokenScopeCommitStatusRead, AccessTokenScopeCommitStatusWrite}},
	{"release", AccessTokenScopeCategoryRepository, []AccessTokenScope{AccessTokenScopeReleaseRead, AccessTokenScopeReleaseWrite, AccessTokenScopeReleaseManage}},
	{"wiki", AccessTokenScopeCategoryRepository, []AccessTokenScope{AccessTokenScopeWikiRead, AccessTokenScopeWikiWrite, AccessTokenScopeWikiManage}},
	{"actions_run", AccessTokenScopeCategoryRepository, []AccessTokenScope{AccessTokenScopeActionsRunRead, AccessTokenScopeActionsRunWrite, AccessTokenScopeActionsRunManage}},
	{"issue", AccessTokenScopeCategoryIssue, []AccessTokenScope{AccessTokenScopeIssueRead, AccessTokenScopeIssueWrite, AccessTokenScopeIssueManage}},
	{"package", AccessTokenScopeCategoryPackage, []AccessTokenScope{AccessTokenScopePackageRead, AccessTokenScopePackageWrite, AccessTokenScopePackageManage}},
}

// FineScopeCategory returns the category of a fine-grained scope, false for any other scope.
func FineScopeCategory(scope AccessTokenScope) (AccessTokenScopeCategory, bool) {
	for _, r := range AccessTokenScopeResources {
		if slices.Contains(r.Levels, scope) {
			return r.Category, true
		}
	}
	return 0, false
}

// FineScopeLevel returns the level (Read, Write or Manage) of a fine-grained scope, NoAccess for any other scope.
func FineScopeLevel(scope AccessTokenScope) AccessTokenScopeLevel {
	for _, r := range AccessTokenScopeResources {
		if i := slices.Index(r.Levels, scope); i >= 0 {
			return AccessTokenScopeLevel(i + 1)
		}
	}
	return NoAccess
}

// accessTokenScopeBitmap represents a bitmap of access token scopes.
type accessTokenScopeBitmap uint64

// Bitmap of each scope, including the child scopes.
const (
	// AccessTokenScopeAllBits is the bitmap of all access token scopes
	accessTokenScopeAllBits accessTokenScopeBitmap = accessTokenScopeWriteActivityPubBits |
		accessTokenScopeWriteAdminBits | accessTokenScopeWriteMiscBits | accessTokenScopeWriteNotificationBits |
		accessTokenScopeWriteOrganizationBits | accessTokenScopeWritePackageBits | accessTokenScopeWriteIssueBits |
		accessTokenScopeWriteRepositoryBits | accessTokenScopeWriteUserBits

	accessTokenScopePublicOnlyBits accessTokenScopeBitmap = 1 << iota

	accessTokenScopeReadActivityPubBits  accessTokenScopeBitmap = 1 << iota
	accessTokenScopeWriteActivityPubBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadActivityPubBits

	accessTokenScopeReadAdminBits  accessTokenScopeBitmap = 1 << iota
	accessTokenScopeWriteAdminBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadAdminBits

	accessTokenScopeReadMiscBits  accessTokenScopeBitmap = 1 << iota
	accessTokenScopeWriteMiscBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadMiscBits

	accessTokenScopeReadNotificationBits  accessTokenScopeBitmap = 1 << iota
	accessTokenScopeWriteNotificationBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadNotificationBits

	accessTokenScopeReadOrganizationBits  accessTokenScopeBitmap = 1 << iota
	accessTokenScopeWriteOrganizationBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadOrganizationBits

	accessTokenScopeReadPackageBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopePackageReadBits
	accessTokenScopeWritePackageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadPackageBits | accessTokenScopePackageManageBits

	accessTokenScopeReadIssueBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopeIssueReadBits
	accessTokenScopeWriteIssueBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadIssueBits | accessTokenScopeIssueManageBits

	accessTokenScopeReadRepositoryBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopeRepositoryFineReadBits
	accessTokenScopeWriteRepositoryBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadRepositoryBits | accessTokenScopeRepositoryFineAllBits

	accessTokenScopeReadUserBits  accessTokenScopeBitmap = 1 << iota
	accessTokenScopeWriteUserBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReadUserBits

	// fine-grained scopes: each level includes the lower ones
	accessTokenScopeCodeReadBits   accessTokenScopeBitmap = 1 << iota
	accessTokenScopeCodeWriteBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopeCodeReadBits
	accessTokenScopeCodeManageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeCodeWriteBits

	accessTokenScopePullRequestReadBits   accessTokenScopeBitmap = 1 << iota
	accessTokenScopePullRequestWriteBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopePullRequestReadBits
	accessTokenScopePullRequestManageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopePullRequestWriteBits

	accessTokenScopeCommitStatusReadBits  accessTokenScopeBitmap = 1 << iota
	accessTokenScopeCommitStatusWriteBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeCommitStatusReadBits

	accessTokenScopeReleaseReadBits   accessTokenScopeBitmap = 1 << iota
	accessTokenScopeReleaseWriteBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopeReleaseReadBits
	accessTokenScopeReleaseManageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeReleaseWriteBits

	accessTokenScopeWikiReadBits   accessTokenScopeBitmap = 1 << iota
	accessTokenScopeWikiWriteBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopeWikiReadBits
	accessTokenScopeWikiManageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeWikiWriteBits

	accessTokenScopeActionsRunReadBits   accessTokenScopeBitmap = 1 << iota
	accessTokenScopeActionsRunWriteBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopeActionsRunReadBits
	accessTokenScopeActionsRunManageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeActionsRunWriteBits

	accessTokenScopeIssueReadBits   accessTokenScopeBitmap = 1 << iota
	accessTokenScopeIssueWriteBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopeIssueReadBits
	accessTokenScopeIssueManageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopeIssueWriteBits

	accessTokenScopePackageReadBits   accessTokenScopeBitmap = 1 << iota
	accessTokenScopePackageWriteBits  accessTokenScopeBitmap = 1<<iota | accessTokenScopePackageReadBits
	accessTokenScopePackageManageBits accessTokenScopeBitmap = 1<<iota | accessTokenScopePackageWriteBits

	// accessTokenScopeLastBit must stay below 1<<63: the bitmap is a uint64
	accessTokenScopeLastBit accessTokenScopeBitmap = 1 << iota

	// The current implementation only supports up to 64 token scopes.
	// If we need to support > 64 scopes,
	// refactoring the whole implementation in this file (and only this file) is needed.
)

// The fine-grained scopes a repository category scope implies: its read scope the read level, its write scope all.
const (
	accessTokenScopeRepositoryFineReadBits = accessTokenScopeCodeReadBits | accessTokenScopePullRequestReadBits |
		accessTokenScopeCommitStatusReadBits | accessTokenScopeReleaseReadBits | accessTokenScopeWikiReadBits |
		accessTokenScopeActionsRunReadBits
	accessTokenScopeRepositoryFineAllBits = accessTokenScopeCodeManageBits | accessTokenScopePullRequestManageBits |
		accessTokenScopeCommitStatusWriteBits | accessTokenScopeReleaseManageBits | accessTokenScopeWikiManageBits |
		accessTokenScopeActionsRunManageBits
)

// allAccessTokenScopes contains all access token scopes.
// The order is important: parent scope must precede child scopes.
var allAccessTokenScopes = []AccessTokenScope{
	AccessTokenScopePublicOnly,
	AccessTokenScopeWriteActivityPub, AccessTokenScopeReadActivityPub,
	AccessTokenScopeWriteAdmin, AccessTokenScopeReadAdmin,
	AccessTokenScopeWriteMisc, AccessTokenScopeReadMisc,
	AccessTokenScopeWriteNotification, AccessTokenScopeReadNotification,
	AccessTokenScopeWriteOrganization, AccessTokenScopeReadOrganization,
	AccessTokenScopeWritePackage, AccessTokenScopeReadPackage,
	AccessTokenScopeWriteIssue, AccessTokenScopeReadIssue,
	AccessTokenScopeWriteRepository, AccessTokenScopeReadRepository,
	AccessTokenScopeWriteUser, AccessTokenScopeReadUser,
	AccessTokenScopeCodeManage, AccessTokenScopeCodeWrite, AccessTokenScopeCodeRead,
	AccessTokenScopePullRequestManage, AccessTokenScopePullRequestWrite, AccessTokenScopePullRequestRead,
	AccessTokenScopeCommitStatusWrite, AccessTokenScopeCommitStatusRead,
	AccessTokenScopeReleaseManage, AccessTokenScopeReleaseWrite, AccessTokenScopeReleaseRead,
	AccessTokenScopeWikiManage, AccessTokenScopeWikiWrite, AccessTokenScopeWikiRead,
	AccessTokenScopeActionsRunManage, AccessTokenScopeActionsRunWrite, AccessTokenScopeActionsRunRead,
	AccessTokenScopeIssueManage, AccessTokenScopeIssueWrite, AccessTokenScopeIssueRead,
	AccessTokenScopePackageManage, AccessTokenScopePackageWrite, AccessTokenScopePackageRead,
}

// allAccessTokenScopeBits contains all access token scopes.
var allAccessTokenScopeBits = map[AccessTokenScope]accessTokenScopeBitmap{
	AccessTokenScopeAll:               accessTokenScopeAllBits,
	AccessTokenScopePublicOnly:        accessTokenScopePublicOnlyBits,
	AccessTokenScopeReadActivityPub:   accessTokenScopeReadActivityPubBits,
	AccessTokenScopeWriteActivityPub:  accessTokenScopeWriteActivityPubBits,
	AccessTokenScopeReadAdmin:         accessTokenScopeReadAdminBits,
	AccessTokenScopeWriteAdmin:        accessTokenScopeWriteAdminBits,
	AccessTokenScopeReadMisc:          accessTokenScopeReadMiscBits,
	AccessTokenScopeWriteMisc:         accessTokenScopeWriteMiscBits,
	AccessTokenScopeReadNotification:  accessTokenScopeReadNotificationBits,
	AccessTokenScopeWriteNotification: accessTokenScopeWriteNotificationBits,
	AccessTokenScopeReadOrganization:  accessTokenScopeReadOrganizationBits,
	AccessTokenScopeWriteOrganization: accessTokenScopeWriteOrganizationBits,
	AccessTokenScopeReadPackage:       accessTokenScopeReadPackageBits,
	AccessTokenScopeWritePackage:      accessTokenScopeWritePackageBits,
	AccessTokenScopeReadIssue:         accessTokenScopeReadIssueBits,
	AccessTokenScopeWriteIssue:        accessTokenScopeWriteIssueBits,
	AccessTokenScopeReadRepository:    accessTokenScopeReadRepositoryBits,
	AccessTokenScopeWriteRepository:   accessTokenScopeWriteRepositoryBits,
	AccessTokenScopeReadUser:          accessTokenScopeReadUserBits,
	AccessTokenScopeWriteUser:         accessTokenScopeWriteUserBits,

	AccessTokenScopeCodeRead:          accessTokenScopeCodeReadBits,
	AccessTokenScopeCodeWrite:         accessTokenScopeCodeWriteBits,
	AccessTokenScopeCodeManage:        accessTokenScopeCodeManageBits,
	AccessTokenScopePullRequestRead:   accessTokenScopePullRequestReadBits,
	AccessTokenScopePullRequestWrite:  accessTokenScopePullRequestWriteBits,
	AccessTokenScopePullRequestManage: accessTokenScopePullRequestManageBits,
	AccessTokenScopeCommitStatusRead:  accessTokenScopeCommitStatusReadBits,
	AccessTokenScopeCommitStatusWrite: accessTokenScopeCommitStatusWriteBits,
	AccessTokenScopeReleaseRead:       accessTokenScopeReleaseReadBits,
	AccessTokenScopeReleaseWrite:      accessTokenScopeReleaseWriteBits,
	AccessTokenScopeReleaseManage:     accessTokenScopeReleaseManageBits,
	AccessTokenScopeWikiRead:          accessTokenScopeWikiReadBits,
	AccessTokenScopeWikiWrite:         accessTokenScopeWikiWriteBits,
	AccessTokenScopeWikiManage:        accessTokenScopeWikiManageBits,
	AccessTokenScopeActionsRunRead:    accessTokenScopeActionsRunReadBits,
	AccessTokenScopeActionsRunWrite:   accessTokenScopeActionsRunWriteBits,
	AccessTokenScopeActionsRunManage:  accessTokenScopeActionsRunManageBits,
	AccessTokenScopeIssueRead:         accessTokenScopeIssueReadBits,
	AccessTokenScopeIssueWrite:        accessTokenScopeIssueWriteBits,
	AccessTokenScopeIssueManage:       accessTokenScopeIssueManageBits,
	AccessTokenScopePackageRead:       accessTokenScopePackageReadBits,
	AccessTokenScopePackageWrite:      accessTokenScopePackageWriteBits,
	AccessTokenScopePackageManage:     accessTokenScopePackageManageBits,
}

// readAccessTokenScopes maps a scope category to the read permission scope
var accessTokenScopes = map[AccessTokenScopeLevel]map[AccessTokenScopeCategory]AccessTokenScope{
	Read: {
		AccessTokenScopeCategoryActivityPub:  AccessTokenScopeReadActivityPub,
		AccessTokenScopeCategoryAdmin:        AccessTokenScopeReadAdmin,
		AccessTokenScopeCategoryMisc:         AccessTokenScopeReadMisc,
		AccessTokenScopeCategoryNotification: AccessTokenScopeReadNotification,
		AccessTokenScopeCategoryOrganization: AccessTokenScopeReadOrganization,
		AccessTokenScopeCategoryPackage:      AccessTokenScopeReadPackage,
		AccessTokenScopeCategoryIssue:        AccessTokenScopeReadIssue,
		AccessTokenScopeCategoryRepository:   AccessTokenScopeReadRepository,
		AccessTokenScopeCategoryUser:         AccessTokenScopeReadUser,
	},
	Write: {
		AccessTokenScopeCategoryActivityPub:  AccessTokenScopeWriteActivityPub,
		AccessTokenScopeCategoryAdmin:        AccessTokenScopeWriteAdmin,
		AccessTokenScopeCategoryMisc:         AccessTokenScopeWriteMisc,
		AccessTokenScopeCategoryNotification: AccessTokenScopeWriteNotification,
		AccessTokenScopeCategoryOrganization: AccessTokenScopeWriteOrganization,
		AccessTokenScopeCategoryPackage:      AccessTokenScopeWritePackage,
		AccessTokenScopeCategoryIssue:        AccessTokenScopeWriteIssue,
		AccessTokenScopeCategoryRepository:   AccessTokenScopeWriteRepository,
		AccessTokenScopeCategoryUser:         AccessTokenScopeWriteUser,
	},
}

// GetRequiredScopes gets the specific scopes for a given level and categories
func GetRequiredScopes(level AccessTokenScopeLevel, scopeCategories ...AccessTokenScopeCategory) []AccessTokenScope {
	scopes := make([]AccessTokenScope, 0, len(scopeCategories))
	for _, cat := range scopeCategories {
		scopes = append(scopes, accessTokenScopes[level][cat])
	}
	return scopes
}

// ContainsCategory checks if a list of categories contains a specific category
func ContainsCategory(categories []AccessTokenScopeCategory, category AccessTokenScopeCategory) bool {
	return slices.Contains(categories, category)
}

// GetScopeLevelFromAccessMode converts permission access mode to scope level
func GetScopeLevelFromAccessMode(mode perm.AccessMode) AccessTokenScopeLevel {
	switch mode {
	case perm.AccessModeNone:
		return NoAccess
	case perm.AccessModeRead:
		return Read
	case perm.AccessModeWrite:
		return Write
	case perm.AccessModeAdmin:
		return Write
	case perm.AccessModeOwner:
		return Write
	default:
		return NoAccess
	}
}

// parse the scope string into a bitmap, thus removing possible duplicates.
func (s AccessTokenScope) parse() (accessTokenScopeBitmap, error) {
	var bitmap accessTokenScopeBitmap

	// The following is the more performant equivalent of 'for _, v := range strings.Split(remainingScope, ",")' as this is hot code
	remainingScopes := string(s)
	for len(remainingScopes) > 0 {
		i := strings.IndexByte(remainingScopes, ',')
		var v string
		if i < 0 {
			v = remainingScopes
			remainingScopes = ""
		} else if i+1 >= len(remainingScopes) {
			v = remainingScopes[:i]
			remainingScopes = ""
		} else {
			v = remainingScopes[:i]
			remainingScopes = remainingScopes[i+1:]
		}
		singleScope := AccessTokenScope(v)
		if singleScope == "" || singleScope == "sudo" {
			continue
		}
		if singleScope == AccessTokenScopeAll {
			bitmap |= accessTokenScopeAllBits
			continue
		}

		bits, ok := allAccessTokenScopeBits[singleScope]
		if !ok {
			return 0, fmt.Errorf("invalid access token scope: %s", singleScope)
		}
		bitmap |= bits
	}

	return bitmap, nil
}

// StringSlice returns the AccessTokenScope as a []string
func (s AccessTokenScope) StringSlice() []string {
	return strings.Split(string(s), ",")
}

// Normalize returns a normalized scope string without any duplicates.
func (s AccessTokenScope) Normalize() (AccessTokenScope, error) {
	bitmap, err := s.parse()
	if err != nil {
		return "", err
	}

	return bitmap.toScope(), nil
}

func (s AccessTokenScope) HasPermissionScope() bool {
	return s != "" && s != AccessTokenScopePublicOnly
}

// PublicOnly checks if this token scope is limited to public resources
func (s AccessTokenScope) PublicOnly() (bool, error) {
	bitmap, err := s.parse()
	if err != nil {
		return false, err
	}

	return bitmap.hasScope(AccessTokenScopePublicOnly)
}

// HasScope returns true if the string has the given scope
func (s AccessTokenScope) HasScope(scopes ...AccessTokenScope) (bool, error) {
	bitmap, err := s.parse()
	if err != nil {
		return false, err
	}

	for _, s := range scopes {
		if has, err := bitmap.hasScope(s); !has || err != nil {
			return has, err
		}
	}

	return true, nil
}

// HasAnyOfCategory reports whether the scope grants anything of the category: its read or write scope or a
// fine-grained scope of it.
func (s AccessTokenScope) HasAnyOfCategory(category AccessTokenScopeCategory) (bool, error) {
	bitmap, err := s.parse()
	if err != nil {
		return false, err
	}
	return bitmap&allAccessTokenScopeBits[accessTokenScopes[Write][category]] != 0, nil
}

// HasPartOf reports whether the scope grants some of what rule grants at rule's own level: a part of it that its
// next lower level (the category's read scope, or the resource's level below) doesn't grant. So for write:repository
// a token with code:write has part of it and one with read:repository doesn't.
func (s AccessTokenScope) HasPartOf(rule AccessTokenScope) (bool, error) {
	if rule == AccessTokenScopeAll {
		// all has no level of its own: only a token holding all of it
		return s.HasScope(rule)
	}
	bitmap, err := s.parse()
	if err != nil {
		return false, err
	}
	ruleBits, err := rule.parse()
	if err != nil {
		return false, err
	}
	var lower AccessTokenScope
	for _, category := range AllAccessTokenScopeCategories {
		if rule == accessTokenScopes[Write][category] {
			lower = accessTokenScopes[Read][category]
		}
	}
	for _, r := range AccessTokenScopeResources {
		if i := slices.Index(r.Levels, rule); i > 0 {
			lower = r.Levels[i-1]
		}
	}
	return bitmap&(ruleBits&^allAccessTokenScopeBits[lower]) != 0, nil
}

// hasScope returns true if the string has the given scope
func (bitmap accessTokenScopeBitmap) hasScope(scope AccessTokenScope) (bool, error) {
	expectedBits, ok := allAccessTokenScopeBits[scope]
	if !ok {
		return false, fmt.Errorf("invalid access token scope: %s", scope)
	}

	return bitmap&expectedBits == expectedBits, nil
}

// toScope returns a normalized scope string without any duplicates.
func (bitmap accessTokenScopeBitmap) toScope() AccessTokenScope {
	var scopes []string

	// iterate over all scopes, and reconstruct the bitmap
	// if the reconstructed bitmap doesn't change, then the scope is already included
	var reconstruct accessTokenScopeBitmap

	for _, singleScope := range allAccessTokenScopes {
		// no need for error checking here, since we know the scope is valid
		if ok, _ := bitmap.hasScope(singleScope); ok {
			current := reconstruct | allAccessTokenScopeBits[singleScope]
			if current == reconstruct {
				continue
			}

			reconstruct = current
			scopes = append(scopes, string(singleScope))
		}
	}

	scope := AccessTokenScope(strings.Join(scopes, ","))
	scope = AccessTokenScope(strings.ReplaceAll(
		string(scope),
		"write:activitypub,write:admin,write:misc,write:notification,write:organization,write:package,write:issue,write:repository,write:user",
		"all",
	))
	return scope
}
