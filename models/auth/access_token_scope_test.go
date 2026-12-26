// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scopeTestNormalize struct {
	in  AccessTokenScope
	out AccessTokenScope
	err error
}

func TestAccessTokenScope_Normalize(t *testing.T) {
	tests := []scopeTestNormalize{
		{"", "", nil},
		{"write:misc,write:notification,read:package,write:notification,public-only", "public-only,write:misc,write:notification,read:package", nil},
		{"all,sudo", "all", nil},
		{"write:activitypub,write:admin,write:misc,write:notification,write:organization,write:package,write:issue,write:repository,write:user", "all", nil},
		{"write:activitypub,write:admin,write:misc,write:notification,write:organization,write:package,write:issue,write:repository,write:user,public-only", "public-only,all", nil},
	}

	for _, scope := range []string{"activitypub", "admin", "misc", "notification", "organization", "package", "issue", "repository", "user"} {
		tests = append(tests,
			scopeTestNormalize{AccessTokenScope(fmt.Sprintf("read:%s", scope)), AccessTokenScope(fmt.Sprintf("read:%s", scope)), nil},
			scopeTestNormalize{AccessTokenScope(fmt.Sprintf("write:%s", scope)), AccessTokenScope(fmt.Sprintf("write:%s", scope)), nil},
			scopeTestNormalize{AccessTokenScope(fmt.Sprintf("write:%[1]s,read:%[1]s", scope)), AccessTokenScope(fmt.Sprintf("write:%s", scope)), nil},
			scopeTestNormalize{AccessTokenScope(fmt.Sprintf("read:%[1]s,write:%[1]s", scope)), AccessTokenScope(fmt.Sprintf("write:%s", scope)), nil},
			scopeTestNormalize{AccessTokenScope(fmt.Sprintf("read:%[1]s,write:%[1]s,write:%[1]s", scope)), AccessTokenScope(fmt.Sprintf("write:%s", scope)), nil},
		)
	}

	for _, test := range tests {
		t.Run(string(test.in), func(t *testing.T) {
			scope, err := test.in.Normalize()
			assert.Equal(t, test.out, scope)
			assert.Equal(t, test.err, err)
		})
	}
}

type scopeTestHasScope struct {
	in    AccessTokenScope
	scope AccessTokenScope
	out   bool
	err   error
}

func TestAccessTokenScope_HasScope(t *testing.T) {
	tests := []scopeTestHasScope{
		{"read:admin", "write:package", false, nil},
		{"all", "write:package", true, nil},
		{"write:package", "all", false, nil},
		{"public-only", "read:issue", false, nil},
	}

	for _, scope := range []string{"activitypub", "admin", "misc", "notification", "organization", "package", "issue", "repository", "user"} {
		tests = append(tests,
			scopeTestHasScope{
				AccessTokenScope(fmt.Sprintf("read:%s", scope)),
				AccessTokenScope(fmt.Sprintf("read:%s", scope)), true, nil,
			},
			scopeTestHasScope{
				AccessTokenScope(fmt.Sprintf("write:%s", scope)),
				AccessTokenScope(fmt.Sprintf("write:%s", scope)), true, nil,
			},
			scopeTestHasScope{
				AccessTokenScope(fmt.Sprintf("write:%s", scope)),
				AccessTokenScope(fmt.Sprintf("read:%s", scope)), true, nil,
			},
			scopeTestHasScope{
				AccessTokenScope(fmt.Sprintf("read:%s", scope)),
				AccessTokenScope(fmt.Sprintf("write:%s", scope)), false, nil,
			},
		)
	}

	for _, test := range tests {
		t.Run(string(test.in), func(t *testing.T) {
			hasScope, err := test.in.HasScope(test.scope)
			assert.Equal(t, test.out, hasScope)
			assert.Equal(t, test.err, err)
		})
	}
}

func TestAccessTokenScope_FineGrained(t *testing.T) {
	assert.Less(t, uint64(accessTokenScopeLastBit), uint64(1)<<63)

	repoResources := []string{"code", "pull_request", "commit_status", "wiki", "actions_run"}
	for _, r := range AccessTokenScopeResources {
		category := map[AccessTokenScopeCategory]string{
			AccessTokenScopeCategoryRepository: "repository",
			AccessTokenScopeCategoryIssue:      "issue",
			AccessTokenScopeCategoryPackage:    "package",
		}[r.Category]
		if category == "repository" {
			assert.Contains(t, repoResources, r.Name)
		} else {
			assert.Equal(t, category, r.Name)
		}
		readCategory := AccessTokenScope("read:" + category)
		writeCategory := AccessTokenScope("write:" + category)
		for i, level := range r.Levels {
			t.Run(string(level), func(t *testing.T) {
				assert.Equal(t, r.Name+":"+[]string{"read", "write", "manage"}[i], string(level))
				got, ok := FineScopeCategory(level)
				assert.True(t, ok)
				assert.Equal(t, r.Category, got)
				assert.Equal(t, AccessTokenScopeLevel(i+1), FineScopeLevel(level))

				// round trip
				normalized, err := level.Normalize()
				require.NoError(t, err)
				assert.Equal(t, level, normalized)

				// a level includes the lower ones and not the higher ones
				for j, other := range r.Levels {
					has, err := level.HasScope(other)
					require.NoError(t, err)
					assert.Equal(t, j <= i, has, other)
				}

				// the category's write scope implies every level, its read scope the read level only
				has, err := writeCategory.HasScope(level)
				require.NoError(t, err)
				assert.True(t, has)
				has, err = readCategory.HasScope(level)
				require.NoError(t, err)
				assert.Equal(t, i == 0, has)
				has, err = AccessTokenScopeAll.HasScope(level)
				require.NoError(t, err)
				assert.True(t, has)

				// a fine-grained scope never implies a category scope, nor any scope of another resource
				for _, other := range allAccessTokenScopes {
					if slices.Contains(r.Levels, other) {
						continue
					}
					has, err := level.HasScope(other)
					require.NoError(t, err)
					assert.False(t, has, other)
				}

				// normalizing drops a fine-grained scope its category scope already holds
				normalized, err = AccessTokenScope(string(writeCategory) + "," + string(level)).Normalize()
				require.NoError(t, err)
				assert.Equal(t, writeCategory, normalized)

				hasAny, err := level.HasAnyOfCategory(r.Category)
				require.NoError(t, err)
				assert.True(t, hasAny)
				hasAny, err = level.HasAnyOfCategory(AccessTokenScopeCategoryUser)
				require.NoError(t, err)
				assert.False(t, hasAny)
			})
		}
	}

	for _, test := range []scopeTestNormalize{
		{"code:read,code:write", "code:write", nil},
		{"code:manage,code:read,pull_request:read", "code:manage,pull_request:read", nil},
		{"read:repository,code:read,code:write", "read:repository,code:write", nil},
		{"read:repository,write:repository,wiki:manage", "write:repository", nil},
		{"commit_status:write,public-only", "public-only,commit_status:write", nil},
		{"all,package:manage", "all", nil},
		{"commit_status:manage", "", errors.New("invalid access token scope: commit_status:manage")},
		// releases have no fine-grained scope
		{"release:read", "", errors.New("invalid access token scope: release:read")},
		{"release:write", "", errors.New("invalid access token scope: release:write")},
		{"release:manage", "", errors.New("invalid access token scope: release:manage")},
		{"code:admin", "", errors.New("invalid access token scope: code:admin")},
		{"read:code", "", errors.New("invalid access token scope: read:code")},
	} {
		scope, err := test.in.Normalize()
		assert.Equal(t, test.out, scope, test.in)
		assert.Equal(t, test.err, err, test.in)
	}

	for _, test := range []struct {
		scope, rule AccessTokenScope
		has         bool
	}{
		{"read:repository", "write:repository", false},
		{"code:read", "write:repository", false},
		{"code:write", "write:repository", true},
		{"commit_status:write", "write:repository", true},
		{"write:repository", "write:repository", true},
		{"code:read", "read:repository", true},
		{"read:issue", "read:repository", false},
		{"write:repository", "code:manage", true},
		{"code:manage", "code:write", true},
		{"code:read", "code:write", false},
		{"code:write", "code:manage", false},
		{"read:repository", "code:read", true},
		{"issue:write", "write:issue", true},
		{"issue:read", "write:issue", false},
		{"package:manage", "write:repository", false},
		{"read:user", "all", false},
		{"all", "all", true},
	} {
		has, err := test.scope.HasPartOf(test.rule)
		require.NoError(t, err)
		assert.Equal(t, test.has, has, "%s part of %s", test.scope, test.rule)
	}
}

func TestOrderedScopesFineGrained(t *testing.T) {
	scope, err := AccessTokenScope("package:read,read:organization,code:read,issue:write,read:repository,pull_request:write").Normalize()
	require.NoError(t, err)
	assert.Equal(t, []string{"read:repository", "pull_request:write", "issue:write", "package:read", "read:organization"}, scope.OrderedScopes())
}
