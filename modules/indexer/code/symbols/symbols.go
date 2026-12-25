// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package symbols finds the definitions in a source file (functions, methods, types, classes, interfaces,
// constants) for the code index, so a name can be looked up as a definition.
//
// The extraction is pure Go and needs no external program: Go files are parsed with go/parser, TypeScript,
// JavaScript, Python and Java line by line with regular expressions (RE2, linear in the line). The latter is a
// heuristic: it finds definitions in conventionally formatted code, takes the enclosing class from the indentation,
// and may miss or invent a definition in unusual code, which is why lookups are marked search-based.
// universal-ctags is not used: most installs and CI don't have it, and it would run an external program on
// every indexed file.
//
// Work is bounded per file (MaxFileBytes, MaxLineBytes, MaxSymbolsPerFile) and per repository index run (Budget),
// so a hostile file or repository can't stall indexing: past a cap a file simply gets no or fewer symbols.
package symbols

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"time"
)

// Symbol is one definition: Start and End are the byte offsets of its name in the content.
type Symbol struct {
	Name, Kind, Parent string
	Start, End         uint32
}

const (
	// MaxFileBytes is the largest file whose symbols are extracted.
	MaxFileBytes = 1 << 20
	// MaxLineBytes is the longest line the line-based extractors look at (minified code has no useful definitions).
	MaxLineBytes = 1000
	// MaxSymbolsPerFile caps the symbols of one file.
	MaxSymbolsPerFile = 5000
	// MaxRepoBytes and MaxRepoTime cap the extraction of one Budget (one repository index run); MaxRepoTime counts
	// only the time spent extracting, not git or the index.
	MaxRepoBytes = 256 << 20
	MaxRepoTime  = 5 * time.Minute
)

// Budget bounds the extraction of one repository index run; once spent, files get no symbols.
type Budget struct {
	bytes int64
	spent time.Duration
}

// NewBudget starts the budget of one index run.
func NewBudget() *Budget {
	return &Budget{bytes: MaxRepoBytes}
}

// Extract returns the symbols of a file in content order, or nil when the language has no extractor or a cap is
// reached. language is the go-enry name. A file with a NUL byte, which the index skips as binary, gets none.
func (b *Budget) Extract(filename, language string, content []byte) []Symbol {
	extract := extractors[language]
	if extract == nil || len(content) > MaxFileBytes || bytes.IndexByte(content, 0) >= 0 || b.bytes < int64(len(content)) || b.spent >= MaxRepoTime {
		return nil
	}
	b.bytes -= int64(len(content))
	start := time.Now()
	defer func() { b.spent += time.Since(start) }()
	return normalize(extract(filename, content), len(content))
}

var extractors = map[string]func(string, []byte) []Symbol{
	"Go":         extractGo,
	"Python":     extractPython,
	"Java":       extractJava,
	"JavaScript": extractJS,
	"JSX":        extractJS,
	"TypeScript": extractJS,
	"TSX":        extractJS,
}

// normalize sorts the symbols and drops what the index would refuse: empty or overlapping ranges, ranges past the
// end of the content, more than MaxSymbolsPerFile.
func normalize(syms []Symbol, size int) []Symbol {
	slices.SortStableFunc(syms, func(a, b Symbol) int { return int(a.Start) - int(b.Start) })
	out := syms[:0]
	var end uint32
	for _, s := range syms {
		if s.Start >= s.End || s.End > uint32(size) || (len(out) > 0 && s.Start < end) {
			continue
		}
		out = append(out, s)
		end = s.End
		if len(out) == MaxSymbolsPerFile {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractGo(filename string, content []byte) []Symbol {
	fset := token.NewFileSet()
	// a file with syntax errors still yields the declarations parsed before them
	f, _ := parser.ParseFile(fset, filename, content, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	var syms []Symbol
	add := func(id *ast.Ident, kind, parent string) {
		if id == nil || id.Name == "_" || !id.Pos().IsValid() {
			return
		}
		start := fset.File(id.Pos()).Offset(id.Pos())
		syms = append(syms, Symbol{Name: id.Name, Kind: kind, Parent: parent, Start: uint32(start), End: uint32(start + len(id.Name))})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && len(d.Recv.List) > 0 {
				add(d.Name, "method", receiverType(d.Recv.List[0].Type))
			} else {
				add(d.Name, "function", "")
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					kind := "type"
					switch t := s.Type.(type) {
					case *ast.StructType:
						kind = "struct"
					case *ast.InterfaceType:
						kind = "interface"
						add(s.Name, kind, "")
						for _, m := range t.Methods.List {
							if _, ok := m.Type.(*ast.FuncType); ok {
								for _, n := range m.Names {
									add(n, "method", s.Name.Name)
								}
							}
						}
						continue
					}
					add(s.Name, kind, "")
				case *ast.ValueSpec:
					kind := "variable"
					if d.Tok == token.CONST {
						kind = "constant"
					}
					for _, n := range s.Names {
						add(n, kind, "")
					}
				}
			}
		}
	}
	return syms
}

// receiverType is the type name of a method receiver: T, *T, T[P] or *T[P].
func receiverType(expr ast.Expr) string {
	for {
		switch t := expr.(type) {
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr = t.X
		case *ast.IndexListExpr:
			expr = t.X
		case *ast.ParenExpr:
			expr = t.X
		case *ast.Ident:
			return t.Name
		default:
			return ""
		}
	}
}
