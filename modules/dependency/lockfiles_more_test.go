// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parseFixtureFull is parseFixture with the Info of the parse.
func parseFixtureFull(t *testing.T, rel string) *Result {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", rel))
	require.NoError(t, err)
	find := func(name string, _ bool) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", path.Dir(rel), name))
		if err != nil {
			return nil
		}
		return b
	}
	res, err := FormatFor(path.Base(rel)).ParseFull(t.Context(), data, find, DefaultMaxDependencies)
	require.NoError(t, err, rel)
	return res
}

func countDirect(deps []Dependency) int {
	n := 0
	for _, d := range deps {
		if d.Direct {
			n++
		}
	}
	return n
}

// The expected counts were taken from the fixtures with Python's tomllib (the packages that are no workspace
// member and not on the disk, by name and version) and, for Gradle, by counting the module lines.
func TestUVLock(t *testing.T) {
	res := parseFixtureFull(t, "pydantic/uv.lock")
	assert.Len(t, res.Deps, 165)
	assert.Equal(t, 59, countDirect(res.Deps), "what the two workspace members depend on")
	assert.Equal(t, []string{".", "pydantic-core"}, res.Info.Dirs)
	m := index(res.Deps)
	assert.NotContains(t, m, "pydantic@", "the workspace members are the project, not dependencies")
	for k := range m {
		assert.False(t, strings.HasPrefix(k, "pydantic-core@"), k)
	}
	assert.True(t, m["typing-extensions@4.16.0"].Direct)
	py := FormatFor("pyproject.toml")
	locks := map[string]*Info{"uv.lock": &res.Info}
	assert.True(t, py.Covered("pyproject.toml", locks, nil))
	assert.True(t, py.Covered("pydantic-core/pyproject.toml", locks, nil))

	t.Run("sources", func(t *testing.T) {
		m := parseText(t, "uv.lock", `version = 1
[[package]]
name = "app"
version = "0.1.0"
source = { editable = "." }
dependencies = [
    { name = "Requests" },
]

[package.optional-dependencies]
web = [{ name = "flask", extra = ["async"] }]

[package.dev-dependencies]
dev = [
    { name = "pytest" },
]

[[package]]
name = "lib"
version = "0.1.0"
source = { virtual = "./packages/lib/" }

[[package]]
name = "outside"
source = { editable = "../outside" }

[[package]]
name = "local"
version = "1.0"
source = { directory = "vendor/local" }

[[package]]
name = "wheel"
version = "1.0"
source = { path = "dist/wheel-1.0-py3-none-any.whl" }

[[package]]
name = "requests"
version = "2.32.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "flask"
version = "3.0.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "pytest"
version = "8.0.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "idna"
version = "3.7"
source = { git = "https://github.com/kjd/idna?rev=v3.7#1234" }
`, nil)
		assert.Equal(t, map[string]Dependency{
			"requests@2.32.0": {Ecosystem: PyPI, Name: "requests", Version: "2.32.0", Direct: true},
			"flask@3.0.0":     {Ecosystem: PyPI, Name: "flask", Version: "3.0.0", Direct: true},
			"pytest@8.0.0":    {Ecosystem: PyPI, Name: "pytest", Version: "8.0.0", Direct: true},
			"idna@3.7":        {Ecosystem: PyPI, Name: "idna", Version: "3.7"},
		}, m)
		res, err := FormatFor("uv.lock").ParseFull(t.Context(), []byte("[manifest]\nmembers = [\"a\", \"b\", \"c\"]\n[[package]]\nname = \"a\"\nsource = { editable = \"./packages/lib/\" }\n[[package]]\nname = \"b\"\nsource = { virtual = \"../x\" }\n[[package]]\nname = \"c\"\nsource = { editable = \"/etc\" }\n"), nil, 10)
		require.NoError(t, err)
		assert.Equal(t, []string{".", "packages/lib"}, res.Info.Dirs, "a member outside the lock's directory covers nothing")
	})

	t.Run("virtual workspace root", func(t *testing.T) {
		// the root is no package: its requirements and groups are in the [manifest]
		m := parseText(t, "uv.lock", `version = 1

[manifest]
members = ["core"]
requirements = [{ name = "HTTPX", specifier = ">=0.27" }]

[manifest.dependency-groups]
dev = [{ name = "pytest" }]

[[package]]
name = "core"
version = "0.1.0"
source = { editable = "packages/core" }
dependencies = [{ name = "idna" }]

[[package]]
name = "httpx"
version = "0.27.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "pytest"
version = "8.0.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "idna"
version = "3.7"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "other"
version = "1.0"
source = { registry = "https://pypi.org/simple" }
`, nil)
		for _, k := range []string{"httpx@0.27.0", "pytest@8.0.0", "idna@3.7"} {
			assert.True(t, m[k].Direct, k)
		}
		assert.False(t, m["other@1.0"].Direct)
		assert.Len(t, m, 4)
	})

	t.Run("path dependency outside the workspace", func(t *testing.T) {
		res, err := FormatFor("uv.lock").ParseFull(t.Context(), []byte(`[manifest]
members = ["app"]

[[package]]
name = "app"
source = { editable = "." }
dependencies = [{ name = "outside" }, { name = "requests" }]

[[package]]
name = "outside"
source = { editable = "../outside" }
dependencies = [{ name = "left-pad" }]

[[package]]
name = "tools"
source = { virtual = "tools" }
dependencies = [{ name = "rich" }]

[[package]]
name = "requests"
version = "2.32.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "left-pad"
version = "1.0"
source = { registry = "https://pypi.org/simple" }

[[package]]
name = "rich"
version = "13.0"
source = { registry = "https://pypi.org/simple" }
`), nil, 10)
		require.NoError(t, err)
		m := index(res.Deps)
		assert.Len(t, m, 3, "the local packages are no rows")
		assert.True(t, m["requests@2.32.0"].Direct)
		assert.False(t, m["left-pad@1.0"].Direct, "a dependency of a path dependency outside the workspace")
		assert.False(t, m["rich@13.0"].Direct, "a dependency of an editable package that is no member")
		assert.Equal(t, []string{"."}, res.Info.Dirs, "only the named members are covered")
	})
}

func TestPDMLock(t *testing.T) {
	res := parseFixtureFull(t, "pdm/pdm.lock")
	assert.Len(t, res.Deps, 94, "99 tables, of which 5 repeat a package for its extras")
	assert.Equal(t, 37, countDirect(res.Deps), "the packages the pyproject.toml next to it asks for")
	assert.Nil(t, res.Info.Dirs, "pdm.lock has no workspaces")

	m := parseText(t, "pdm.lock", `[metadata]
groups = ["default"]

[[package]]
name = "rich"
version = "13.7.0"
dependencies = [
    "markdown-it-py>=2.2.0",
]

[[package]]
name = "rich"
version = "13.7.0"
extras = ["jupyter"]

[[package]]
name = "mylib"
version = "0.1.0"
path = "./libs/mylib"
editable = true

[[package]]
name = "vendored"
version = "1.0"
url = "file:///${PROJECT_ROOT}/vendor/vendored-1.0.tar.gz"

[[package]]
name = "remote"
version = "2.0"
url = "https://example.test/remote-2.0.tar.gz"
`, func(n string, _ bool) []byte {
		if n == "pyproject.toml" {
			return []byte("[project]\ndependencies = [\"Rich>=13\"]\n")
		}
		return nil
	})
	assert.Equal(t, map[string]Dependency{
		"rich@13.7.0": {Ecosystem: PyPI, Name: "rich", Version: "13.7.0", Direct: true},
		"remote@2.0":  {Ecosystem: PyPI, Name: "remote", Version: "2.0"},
	}, m)
}

func TestGradleLock(t *testing.T) {
	deps := parseFixture(t, "solr/gradle.lockfile")
	assert.Len(t, deps, 25)
	assert.Contains(t, index(deps), "org.apache.commons:commons-lang3@3.20.0")
	deps = parseFixture(t, "solr/solr/solrj/gradle.lockfile")
	assert.Len(t, deps, 179)
	assert.Zero(t, countDirect(deps), "the lock file doesn't tell what the build asks for")

	m := parseText(t, "buildscript-gradle.lockfile", "# This is a Gradle generated file for dependency locking.\r\ncom.diffplug.spotless:spotless-plugin-gradle:6.25.0=classpath\r\nempty=\r\n", nil)
	assert.Equal(t, map[string]Dependency{
		"com.diffplug.spotless:spotless-plugin-gradle@6.25.0": {Ecosystem: Maven, Name: "com.diffplug.spotless:spotless-plugin-gradle", Version: "6.25.0"},
	}, m)
	assert.Equal(t, "pkg:maven/com.diffplug.spotless/spotless-plugin-gradle@6.25.0", PURL(Maven, "com.diffplug.spotless:spotless-plugin-gradle", "6.25.0"))
}

func TestMoreLockfilesFailClosed(t *testing.T) {
	for name, cases := range map[string]map[string]string{
		"gradle.lockfile": {
			"other line":           "a:b:1=compileClasspath\nsomething else\n",
			"no configurations":    "a:b:1\n",
			"four parts":           "a:b:c:1=compileClasspath\n",
			"lone carriage return": "a:b:1=x\rc:d:2=x\n",
			"space in a value":     "a:b:1 =x\n",
		},
		"uv.lock": {
			"name twice":             "[[package]]\nname = \"a\"\nname = \"b\"\nversion = \"1\"\n",
			"source as a table":      "[[package]]\nname = \"a\"\n[package.source]\nregistry = \"x\"\n",
			"dotted source":          "[[package]]\nname = \"a\"\nsource.editable = \".\"\n",
			"name no string":         "[[package]]\nname = 1\n",
			"source no table":        "[[package]]\nname = \"a\"\nsource = \"registry\"\n",
			"editable no string":     "[[package]]\nname = \"a\"\nsource = { editable = 1 }\n",
			"dependency no table":    "[[package]]\nname = \"a\"\nsource = { editable = \".\" }\ndependencies = [\"b\"]\n",
			"dependency no name":     "[[package]]\nname = \"a\"\nsource = { editable = \".\" }\ndependencies = [{ version = \"1\" }]\n",
			"dev table twice":        "[[package]]\nname = \"a\"\n[package.dev-dependencies]\ndev = []\n[package.dev-dependencies]\ndev = []\n",
			"nested dev table":       "[[package]]\nname = \"a\"\n[package.dev-dependencies.x]\ndev = []\n",
			"dev as a value":         "[[package]]\nname = \"a\"\ndev-dependencies = { dev = [] }\n",
			"package table":          "[package]\nname = \"a\"\n",
			"subtable first":         "[package.dev-dependencies]\ndev = []\n",
			"unterminated array":     "[[package]]\nname = \"a\"\nwheels = [\n",
			"not toml":               "[[package]]\nname = \"a\"\n<<<<<<< HEAD\n",
			"lone carriage return":   "[[package]]\rname = \"a\"\n",
			"path no string":         "[[package]]\nname = \"a\"\nsource = { path = 1 }\n",
			"directory no string":    "[[package]]\nname = \"a\"\nsource = { directory = true }\n",
			"manifest twice":         "[manifest]\nmembers = []\n[manifest]\nrequirements = []\n",
			"members twice":          "[manifest]\nmembers = [\"a\"]\nmembers = [\"b\"]\n",
			"member no string":       "[manifest]\nmembers = [1]\n",
			"dotted requirements":    "[manifest]\nrequirements.x = 1\n",
			"requirement no name":    "[manifest]\nrequirements = [{ specifier = \">=1\" }]\n",
			"groups as a value":      "[manifest]\ndependency-groups = { dev = [] }\n",
			"groups twice":           "[manifest.dependency-groups]\ndev = []\n[manifest.dependency-groups]\ndev = []\n",
			"group no table":         "[manifest.dependency-groups]\ndev = [\"pytest\"]\n",
			"package under manifest": "[manifest]\n[package.dev-dependencies]\ndev = []\n",
		},
		"pdm.lock": {
			"version twice":  "[[package]]\nname = \"a\"\nversion = \"1\"\nversion = \"2\"\n",
			"path dotted":    "[[package]]\nname = \"a\"\npath.x = \"1\"\n",
			"url no string":  "[[package]]\nname = \"a\"\nurl = 1\n",
			"path no string": "[[package]]\nname = \"a\"\nversion = \"1\"\npath = 1\n",
		},
	} {
		for c, content := range cases {
			_, err := FormatFor(name).Parse(t.Context(), []byte(content), nil)
			require.ErrorIs(t, err, ErrParse, "%s: %s", name, c)
		}
	}
	// a [[package]] inside a multi-line string is text, not a table
	m := parseText(t, "uv.lock", "[[package]]\nname = \"a\"\nversion = \"1\"\nsource = { registry = \"x\" }\nsummary = \"\"\"\n[[package]]\nname = \"evil\"\n\"\"\"\n", nil)
	assert.Equal(t, []string{"a@1"}, keys(m))
	m = parseText(t, "pdm.lock", "[[package]]\nname = \"a\"\nversion = \"1\"\nsummary = '''\n[[package]]\nname = \"evil\"\n'''\n", nil)
	assert.Equal(t, []string{"a@1"}, keys(m))
}

func keys(m map[string]Dependency) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
