// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"net/http"
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/auth"
	"forgejo.org/services/contexttest"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoRefPath(t *testing.T) {
	for ref, want := range map[string]string{
		"user2/repo1":        "/repos/user2/repo1/branches",
		"org/proj/api":       "/repos/org/proj/api/-/branches",
		"o/a b":              "/repos/o/a%20b/branches",
		"o/p/r?x=1#frag":     "/repos/o/p/r%3Fx=1%23frag/-/branches",
		"o/%2e%2e":           "/repos/o/%252e%252e/branches",
		"user2/repo1.git":    "/repos/user2/repo1.git/branches",
		"org/proj/api/extra": "",
		"user2":              "",
		"user2/":             "",
		"/repo1":             "",
		"user2/../repo1":     "",
		"./repo1":            "",
		"":                   "",
	} {
		got, err := repoRef{ref}.path("/branches")
		if want == "" {
			require.Error(t, err, ref)
			continue
		}
		require.NoError(t, err, ref)
		assert.Equal(t, want, got, ref)
	}
	assert.Equal(t, "dir/a%20b/c%3F.md", escapePath("/dir/a b/c?.md/"))
}

func TestCapture(t *testing.T) {
	w := &capture{limit: 5}
	n, err := w.Write([]byte("abc"))
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.False(t, w.over)
	n, err = w.Write([]byte("defgh"))
	require.ErrorIs(t, err, errTooLarge) // refused, so the handler stops writing
	assert.Equal(t, 2, n)
	assert.True(t, w.over)
	assert.Equal(t, "abcde", w.body.String())
	w.WriteHeader(404)
	assert.Equal(t, 200, w.status)
	n, err = w.Write([]byte("more"))
	require.ErrorIs(t, err, errTooLarge)
	assert.Zero(t, n)
	assert.Equal(t, "abcde", w.body.String())

	exact := &capture{limit: 3}
	_, err = exact.Write([]byte("abc"))
	require.NoError(t, err)
	assert.False(t, exact.over)
}

func TestAPIRedirect(t *testing.T) {
	defer test.MockVariableValue(&setting.AppSubURL, "/sub")()
	for loc, want := range map[string]string{
		"/sub/api/v1/repos/user2/repo1":                 "/api/v1/repos/user2/repo1",
		"/sub/api/v1/repos/user2/repo1/raw/a%20b?ref=x": "/api/v1/repos/user2/repo1/raw/a%20b?ref=x",
		"/sub/api/v1/repos/org/proj/api/-":              "/api/v1/repos/org/proj/api/-",
		"/api/v1/repos/user2/repo1":                     "", // outside the sub-URL
		"/sub/user2/repo1":                              "", // a web page
		"/sub/api/v1":                                   "",
		"/sub/api/forgejo/v1/version":                   "",
		"https://evil.example/sub/api/v1/repos/a/b":     "",
		"//evil.example/sub/api/v1/repos/a/b":           "",
		"":                                              "",
	} {
		got := apiRedirect(loc)
		if want == "" {
			assert.Nil(t, got, loc)
			continue
		}
		require.NotNil(t, got, loc)
		assert.Equal(t, want, got.String(), loc)
	}
}

func TestPageLimit(t *testing.T) {
	assert.Equal(t, 30, page{}.limit())
	assert.Equal(t, 100, page{Limit: 1000}.limit())
	assert.Equal(t, "limit=7&page=1", page{Limit: 7, Page: -3}.query(nil).Encode())
}

// TestToolPanic checks that a panic of the API answering a tool is a tool error: the SDK runs tools on goroutines of
// its own, where an unrecovered panic would end the process.
func TestToolPanic(t *testing.T) {
	ctx, _ := contexttest.MockAPIContext(t, "/api/mcp")
	ctx.SetAuthentication(&auth.UnauthenticatedResult{})
	c := &caller{api: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }), ctx: ctx}
	s := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	add(s, c, "boom", "panics", nil, func(k *call, in repoRef) (any, error) {
		return k.repoObject(in, "", nil)
	})
	st, ct := mcp.NewInMemoryTransports()
	_, err := s.Connect(t.Context(), st, nil)
	require.NoError(t, err)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	defer cs.Close()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "boom", Arguments: map[string]any{"repo": "a/b"}})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Equal(t, "500 Internal Server Error", res.Content[0].(*mcp.TextContent).Text)
}
