// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

type imports map[string]*types.Package

func (i imports) Import(path string) (*types.Package, error) { return i[path], nil }

// load type-checks small stand-ins of the real packages, each a path and its source, in dependency order.
func load(t *testing.T, sources ...[2]string) (pkgs []*packages.Package) {
	t.Helper()
	known, fset := imports{}, token.NewFileSet()
	for _, src := range sources {
		file, err := parser.ParseFile(fset, src[0]+".go", src[1], 0)
		require.NoError(t, err)
		info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
		pkg, err := (&types.Config{Importer: known}).Check(src[0], fset, []*ast.File{file}, info)
		require.NoError(t, err)
		known[src[0]] = pkg
		pkgs = append(pkgs, &packages.Package{PkgPath: src[0], Types: pkg, TypesInfo: info, Syntax: []*ast.File{file}})
	}
	return pkgs
}

func TestScan(t *testing.T) {
	pkgs := load(t,
		[2]string{"os", `package os; func ReadFile(string) {}; func Getenv(string) {}`},
		[2]string{"forgejo.org/modules/setting", `package setting; var RepoRootPath string; func RepoSharesRoot() string { return "" }`},
		[2]string{"forgejo.org/modules/repostorage", `package repostorage
			func SharePath() string { return "" }; func Path() string { return "" }; func CheckedPath() string { return "" }; func WikiPath() string { return "" }`},
		[2]string{"forgejo.org/modules/git", `package git
			import "os"
			type Command struct{}
			type Repository struct { Path string }
			type Commit struct { ID string }
			func NewCommand() *Command { return nil }
			func OpenRepository() *Repository { NewCommand(); return nil }
			func (r *Repository) GetCommit() *Commit { r.run(); return nil }
			func (r *Repository) run() { NewCommand() }
			func (c *Commit) Summary() string { return c.ID }
			func Hook() { os.ReadFile("") }
			func Env() { os.Getenv("") }`},
		[2]string{"forgejo.org/modules/gitpod", `package gitpod; import "forgejo.org/modules/git"; func RunOp(op string, local func()) { git.NewCommand() }`},
		[2]string{"forgejo.org/models/user", `package user; func UserPath() string { return "" }`},
		[2]string{"forgejo.org/models/repo", `package repo
			func RepoPath() string { return "" }; func GroupRepoPath() string { return "" }; func WikiPath() string { return "" }
			func GroupWikiPath() string { return "" }; func GroupPath() string { return "" }
			type Repository struct{}; func (*Repository) RepoPath() string { return "" }; func (*Repository) WikiPath() string { return "" }
			type RepoMove struct{}; func (*RepoMove) SourcePath() string { return "" }; func (*RepoMove) TargetPath() string { return "" }`},
		[2]string{"forgejo.org/models/snippet", `package snippet
			func OwnerPath() string { return "" }; type Snippet struct{}; func (*Snippet) RepoPath() string { return "" }`},
		[2]string{"forgejo.org/routers/web", `package web
			import ("forgejo.org/modules/git"; "forgejo.org/modules/gitpod"; "forgejo.org/models/repo")
			type ctx struct { GitRepo *git.Repository }
			var open = func() { git.OpenRepository() }
			func (c *ctx) page() { c.GitRepo.GetCommit(); c.GitRepo.GetCommit() }
			func opened(r *git.Repository) string { return r.Path }
			func hook() { git.Hook() }
			func remove(r *repo.Repository) { r.RepoPath() }
			func moved() { r := git.OpenRepository(); gitpod.RunOp("x", func() { r.GetCommit() }) }
			func pure(c *git.Commit) { c.Summary(); git.Env() }`},
	)
	uses, err := scan(pkgs)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{
		"routers/web.(package level)": 1,
		"routers/web.ctx.page":        2,
		"routers/web.opened":          1,
		"routers/web.hook":            1,
		"routers/web.remove":          1,
		"routers/web.moved":           1,
		"routers/web.moved[fallback]": 1,
	}, uses)
}

func TestCheck(t *testing.T) {
	_, list, err := parse("# comment\n\na.same\t2\t#798\na.changed\t1\t#799\na.gone\t1\t#800\na.unowned\t1\tTODO\na.kept\t1\tkeep\treason\na.keptwithout\t1\tkeep\n")
	require.NoError(t, err)
	problems := check(map[string]int{"a.same": 2, "a.changed": 2, "a.new": 3, "a.unowned": 1, "a.kept": 1, "a.keptwithout": 1}, list)
	require.Len(t, problems, 5)
	assert.Contains(t, problems[0], "a.changed has 2 uses, 1 are listed")
	assert.Contains(t, problems[1], "a.new runs git")
	assert.Contains(t, problems[2], "a.gone is listed but has no use left")
	assert.Contains(t, problems[3], "a.keptwithout needs an owner")
	assert.Contains(t, problems[4], "a.unowned needs an owner")

	_, _, err = parse("a.x\t1\t#798\na.x\t1\t#798")
	require.ErrorContains(t, err, "listed twice")
}

// The list itself is well formed: every line has an owner.
func TestAllowlist(t *testing.T) {
	text, err := os.ReadFile("allowlist.txt")
	require.NoError(t, err)
	_, list, err := parse(string(text))
	require.NoError(t, err)
	uses := map[string]int{}
	for fn, e := range list {
		uses[fn] = e.count
	}
	assert.Empty(t, check(uses, list))
}
