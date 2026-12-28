// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"archive/zip"
	"bytes"
	"net/http"
	"strings"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/tests"

	"github.com/stretchr/testify/require"
)

// An access token sent in the X-NuGet-ApiKey header is held to its scope on every package registry that accepts the
// header.
func TestPackageAPIKeyHonoursTokenScope(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	// user5 owns privated_org, a private organization, so every package of it is private.
	const root = "/api/packages/privated_org"
	session := loginUser(t, "user5")
	readToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadPackage)
	writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWritePackage)
	otherToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadUser)

	do := func(t *testing.T, method, path, token string, body []byte, status int) {
		t.Helper()
		req := NewRequestWithBody(t, method, root+path, bytes.NewReader(body))
		addNuGetAPIKeyHeader(req, token)
		MakeRequest(t, req, status)
	}

	// "METHOD path" of a publish route, a delete route (if the registry has one) and a read route.
	registries := map[string][3]string{
		"alpine":   {"PUT /alpine/v3/main", "DELETE /alpine/v3/main/x86_64/a.apk", "GET /alpine/v3/main/x86_64/APKINDEX.tar.gz"},
		"alt":      {"PUT /alt/upload", "DELETE /alt/g.repo/x86_64/RPMS.classic/a-1-1.x86_64.rpm", "GET /alt/g.repo/x86_64/RPMS.classic/a-1-1.x86_64.rpm"},
		"arch":     {"PUT /arch/core", "DELETE /arch/core/a/1/x86_64", "GET /arch/core/x86_64/core.db"},
		"cargo":    {"PUT /cargo/api/v1/crates/new", "DELETE /cargo/api/v1/crates/a/1.0.0/yank", "GET /cargo/api/v1/crates"},
		"chef":     {"POST /chef/api/v1/cookbooks", "DELETE /chef/api/v1/cookbooks/a", "GET /chef/api/v1/universe"},
		"composer": {"PUT /composer", "", "GET /composer/list.json"},
		"conan":    {"POST /conan/v1/conans/ConanPackage/1.2/forgejo/test/upload_urls", "DELETE /conan/v1/conans/ConanPackage/1.2/forgejo/test", "GET /conan/v1/conans/search"},
		"conda":    {"PUT /conda/a.tar.bz2", "", "GET /conda/noarch/repodata.json"},
		"cran":     {"PUT /cran/src", "", "GET /cran/src/contrib/PACKAGES"},
		"debian":   {"PUT /debian/pool/d/main/upload", "DELETE /debian/pool/d/main/a/1/amd64", "GET /debian/dists/d/Release"},
		"generic":  {"PUT /generic/a/1/f.bin", "DELETE /generic/a/1", "GET /generic/a/1/f.bin"},
		"go":       {"PUT /go/upload", "", "GET /go/a/@v/list"},
		"helm":     {"POST /helm/api/charts", "", "GET /helm/index.yaml"},
		"maven":    {"PUT /maven/a/b/1/f.jar", "", "GET /maven/a/b/maven-metadata.xml"},
		"npm":      {"PUT /npm/a", "DELETE /npm/a/-rev/1", "GET /npm/a"},
		"nuget":    {"PUT /nuget/", "DELETE /nuget/a/1.0.0", "GET /nuget/query"},
		"pub":      {"POST /pub/api/packages/versions/new/upload", "", "GET /pub/api/packages/a"},
		"pypi":     {"POST /pypi/", "", "GET /pypi/simple/a"},
		"rpm":      {"PUT /rpm/upload", "DELETE /rpm/package/a/1/x86_64", "GET /rpm/package/a/1/x86_64"},
		"rubygems": {"POST /rubygems/api/v1/gems/", "DELETE /rubygems/api/v1/gems/yank", "GET /rubygems/versions"},
		"swift":    {"PUT /swift/s/n/1.0.0", "", "GET /swift/identifiers"},
		"vagrant":  {"PUT /vagrant/a/1.0.0/p", "", "GET /vagrant/a"},
	}
	for name, routes := range registries {
		t.Run(name, func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()

			for i, token := range []string{readToken, readToken, otherToken} {
				if routes[i] == "" {
					continue
				}
				method, path, _ := strings.Cut(routes[i], " ")
				do(t, method, path, token, nil, http.StatusUnauthorized)
			}
		})
	}

	t.Run("conan login", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		// The login mints a token of the same scope: a read token's can't publish, and no package scope means no login.
		req := NewRequest(t, "GET", root+"/conan/v1/users/authenticate")
		addNuGetAPIKeyHeader(req, readToken)
		minted := MakeRequest(t, req, http.StatusOK).Body.String()
		require.NotEmpty(t, minted)

		req = NewRequestWithJSON(t, "POST", root+"/conan/v1/conans/ConanPackage/1.2/forgejo/test/upload_urls", map[string]int64{"conanfile.py": 64}).
			AddTokenAuth("Bearer " + minted)
		MakeRequest(t, req, http.StatusUnauthorized)

		do(t, "GET", "/conan/v1/users/authenticate", otherToken, nil, http.StatusUnauthorized)
	})

	t.Run("nuget with the scope", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		var buf bytes.Buffer
		archive := zip.NewWriter(&buf)
		w, err := archive.Create("package.nuspec")
		require.NoError(t, err)
		_, err = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://schemas.microsoft.com/packaging/2013/05/nuspec.xsd">
	<metadata><id>scope.test</id><version>1.0.0</version><authors>a</authors><description>d</description></metadata>
</package>`))
		require.NoError(t, err)
		require.NoError(t, archive.Close())

		do(t, "PUT", "/nuget/", readToken, buf.Bytes(), http.StatusUnauthorized)
		do(t, "PUT", "/nuget/", writeToken, buf.Bytes(), http.StatusCreated)

		const file = "/nuget/package/scope.test/1.0.0/scope.test.1.0.0.nupkg"
		do(t, "GET", file, otherToken, nil, http.StatusUnauthorized)
		do(t, "GET", file, readToken, nil, http.StatusOK)

		do(t, "DELETE", "/nuget/scope.test/1.0.0", readToken, nil, http.StatusUnauthorized)
		do(t, "DELETE", "/nuget/scope.test/1.0.0", writeToken, nil, http.StatusNoContent)
	})
}
