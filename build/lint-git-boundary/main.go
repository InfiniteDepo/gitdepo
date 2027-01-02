// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// lint-git-boundary keeps the list of the git work the main instances still do themselves (allowlist.txt): the
// functions that run git, open a repository or ask for its path on disk, each with the issue that moves it to the Git
// pods. It fails on a use that isn't listed, on a changed count and on an entry that no longer matches. See
// docs/git-pods.md, "The boundary".
//
// With -update it rewrites the counts, drops the entries that are gone and adds new ones without an owner, which still
// fail until they get one.
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	module       = "forgejo.org/"
	fallbackMark = "[fallback]"
	listFile     = "build/lint-git-boundary/allowlist.txt"
)

// wrappers are the packages that run git for everyone else: what they export is the use to look for, not what they do.
var wrappers = []string{"modules/git", "modules/gitrepo"}

// skipped are the packages that are not the main instances' own git work.
var skipped = []string{
	"modules/git", "modules/gitrepo", "modules/repostorage", // the wrappers and the path functions themselves
	"modules/gitpod", "modules/gitblob", "cmd/hook", "cmd/gitdepo-hook", // run next to git, in the Git pod
	"build", "tests", "models/unittest", "services/contexttest", "routers/api/v1/permissions/tests", // tools and test helpers
	"models/gitea_migrations", "models/forgejo_migrations", "models/forgejo_migrations_legacy", // run once, on old data
}

// paths are the functions and variables that give a place of a repository on disk.
var paths = []string{
	"modules/setting.RepoRootPath",
	"modules/setting.RepoSharesRoot",
	"modules/repostorage.SharePath",
	"modules/repostorage.Path",
	"modules/repostorage.CheckedPath",
	"modules/repostorage.WikiPath",
	"modules/git.Repository.Path",
	"models/user.UserPath",
	"models/repo.RepoPath",
	"models/repo.GroupRepoPath",
	"models/repo.WikiPath",
	"models/repo.GroupWikiPath",
	"models/repo.GroupPath",
	"models/repo.Repository.RepoPath",
	"models/repo.Repository.WikiPath",
	"models/repo.RepoMove.SourcePath",
	"models/repo.RepoMove.TargetPath",
	"models/snippet.OwnerPath",
	"models/snippet.Snippet.RepoPath",
}

// fileFuncs are the functions of os that reach a file, so a wrapper that calls one reaches the disk without git.
var fileFuncs = regexp.MustCompile(`^os\.(Open|OpenFile|OpenRoot|Create|ReadFile|WriteFile|ReadDir|Stat|Lstat|Rename|Remove|RemoveAll|Mkdir|MkdirAll|Link|Symlink|Readlink|Chmod|Truncate)$`)

func in(pkg string, list []string) bool {
	return slices.ContainsFunc(list, func(p string) bool { return pkg == p || strings.HasPrefix(pkg, p+"/") })
}

// name is "pkg.Func" or "pkg.Type.Method", with the package below the module.
func name(obj types.Object) string {
	if obj.Pkg() == nil {
		return obj.Name()
	}
	prefix := strings.TrimPrefix(obj.Pkg().Path(), module) + "."
	if f, ok := obj.(*types.Func); ok {
		if recv := f.Signature().Recv(); recv != nil {
			t := recv.Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			if n, ok := t.(*types.Named); ok {
				prefix += n.Obj().Name() + "."
			}
		}
	}
	return prefix + obj.Name()
}

func origin(obj types.Object) types.Object {
	switch o := obj.(type) {
	case *types.Func:
		return o.Origin()
	case *types.Var:
		return o.Origin()
	}
	return obj
}

// gitFuncs are the functions of the wrappers that run git or reach a file, directly or through another of them.
func gitFuncs(pkgs []*packages.Package) map[types.Object]bool {
	calls := map[types.Object][]types.Object{}
	found := map[types.Object]bool{}
	for _, pkg := range pkgs {
		if !in(strings.TrimPrefix(pkg.PkgPath, module), wrappers) {
			continue
		}
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				self := pkg.TypesInfo.Defs[fn.Name]
				if name(self) == "modules/git.NewCommand" {
					found[self] = true
				}
				ast.Inspect(fn, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						if used, ok := pkg.TypesInfo.Uses[id].(*types.Func); ok {
							calls[self] = append(calls[self], origin(used))
							if used.Pkg() != nil && (used.Pkg().Path() == "os/exec" || fileFuncs.MatchString(name(used))) {
								found[self] = true
							}
						}
					}
					return true
				})
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for fn, used := range calls {
			if !found[fn] && slices.ContainsFunc(used, func(o types.Object) bool { return found[o] }) {
				found[fn], changed = true, true
			}
		}
	}
	return found
}

// find returns the object paths names: "pkg.Name", or "pkg.Type.Member" for a method or a field.
func find(pkgs []*packages.Package, path string) types.Object {
	dir, rest := path[:strings.LastIndex(path, "/")+1], path[strings.LastIndex(path, "/")+1:]
	parts := strings.Split(rest, ".")
	for _, pkg := range pkgs {
		if pkg.PkgPath != module+dir+parts[0] {
			continue
		}
		obj := pkg.Types.Scope().Lookup(parts[1])
		if obj != nil && len(parts) == 3 {
			obj, _, _ = types.LookupFieldOrMethod(obj.Type(), true, pkg.Types, parts[2])
		}
		return obj
	}
	return nil
}

// scan counts the uses per function. A use inside the last argument of gitpod.RunOp runs only when no Git pod does the
// operation, so it gets an entry of its own, marked as a fallback.
func scan(pkgs []*packages.Package) (map[string]int, error) {
	targets := gitFuncs(pkgs)
	for _, path := range paths {
		obj := find(pkgs, path)
		if obj == nil {
			return nil, fmt.Errorf("%s is gone: update paths in build/lint-git-boundary/main.go", path)
		}
		targets[obj] = true
	}

	runOp := find(pkgs, "modules/gitpod.RunOp")
	if runOp == nil {
		return nil, errors.New("modules/gitpod.RunOp is gone: update build/lint-git-boundary/main.go")
	}

	uses := map[string]int{}
	for _, pkg := range pkgs {
		short := strings.TrimPrefix(pkg.PkgPath, module)
		if in(short, skipped) {
			continue
		}
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				key := short + ".(package level)"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					key = name(pkg.TypesInfo.Defs[fn.Name])
				}
				var fallbacks []ast.Node
				ast.Inspect(decl, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						if sel, ok := n.Fun.(*ast.SelectorExpr); ok && pkg.TypesInfo.Uses[sel.Sel] == runOp {
							fallbacks = append(fallbacks, n.Args[len(n.Args)-1])
						}
					case *ast.Ident:
						obj := pkg.TypesInfo.Uses[n]
						if obj == nil || !targets[origin(obj)] {
							return true
						}
						if slices.ContainsFunc(fallbacks, func(f ast.Node) bool { return f.Pos() <= n.Pos() && n.End() <= f.End() }) {
							uses[key+fallbackMark]++
						} else {
							uses[key]++
						}
					}
					return true
				})
			}
		}
	}
	return uses, nil
}

// entry is a line of the list: "function count owner note".
type entry struct {
	count       int
	owner, note string
}

var issue = regexp.MustCompile(`^#[0-9]+$`)

func parse(text string) (comments []string, list map[string]entry, err error) {
	list = map[string]entry{}
	for i, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			comments = append(comments, line)
			continue
		}
		f := strings.SplitN(line, "\t", 4)
		if len(f) < 3 {
			return nil, nil, fmt.Errorf("%s:%d: want function, count and owner, separated by tabs", listFile, i+1)
		}
		e := entry{owner: f[2]}
		if len(f) == 4 {
			e.note = f[3]
		}
		if e.count, err = strconv.Atoi(f[1]); err != nil {
			return nil, nil, fmt.Errorf("%s:%d: %w", listFile, i+1, err)
		}
		if _, ok := list[f[0]]; ok {
			return nil, nil, fmt.Errorf("%s:%d: %s is listed twice", listFile, i+1, f[0])
		}
		list[f[0]] = e
	}
	return comments, list, nil
}

// check compares the uses with the list.
func check(uses map[string]int, list map[string]entry) (problems []string) {
	for _, fn := range slices.Sorted(maps.Keys(uses)) {
		e, ok := list[fn]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s runs git or reaches a repository on disk (%d uses) and is not listed", fn, uses[fn]))
		case e.count != uses[fn]:
			problems = append(problems, fmt.Sprintf("%s has %d uses, %d are listed", fn, uses[fn], e.count))
		}
	}
	for _, fn := range slices.Sorted(maps.Keys(list)) {
		e := list[fn]
		if uses[fn] == 0 {
			problems = append(problems, fn+" is listed but has no use left: remove its line")
		}
		if !issue.MatchString(e.owner) && (e.owner != "keep" || e.note == "") {
			problems = append(problems, fn+` needs an owner: the issue that moves it ("#798"), or "keep" with a reason`)
		}
	}
	return problems
}

func run(update bool) error {
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports | packages.NeedDeps |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedSyntax,
		BuildFlags: []string{"-tags=sqlite sqlite_unlock_notify"},
	}, ".", "./cmd/...", "./models/...", "./modules/...", "./routers/...", "./services/...")
	if err != nil {
		return err
	}
	if packages.PrintErrors(pkgs) > 0 {
		return errors.New("the code doesn't compile")
	}
	uses, err := scan(pkgs)
	if err != nil {
		return err
	}
	text, err := os.ReadFile(listFile)
	if err != nil {
		return err
	}
	comments, list, err := parse(string(text))
	if err != nil {
		return err
	}
	if update {
		lines := comments
		for _, fn := range slices.Sorted(maps.Keys(uses)) {
			e, ok := list[fn]
			if !ok {
				e.owner = "TODO"
			}
			e.count = uses[fn]
			list[fn] = e
			lines = append(lines, strings.TrimRight(fmt.Sprintf("%s\t%d\t%s\t%s", fn, e.count, e.owner, e.note), "\t"))
		}
		maps.DeleteFunc(list, func(fn string, _ entry) bool { return uses[fn] == 0 })
		if err := os.WriteFile(listFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			return err
		}
	}
	if problems := check(uses, list); len(problems) > 0 {
		return fmt.Errorf("%s\n\nThe main instances must not gain git work: add a typed operation to modules/gitpod instead (docs/git-pods.md, \"The boundary\"). "+
			"When that can't be done yet, run `make lint-git-boundary-update` and give the new lines in %s an owner", strings.Join(problems, "\n"), listFile)
	}
	return nil
}

func main() {
	update := flag.Bool("update", false, "rewrite the counts of the list")
	flag.Parse()
	if err := run(*update); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
