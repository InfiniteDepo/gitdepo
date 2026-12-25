// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package symbols

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// defs lists the symbols as "kind name" or "kind parent.name", and checks that each range covers its name.
func defs(t *testing.T, language, content string) []string {
	t.Helper()
	var out []string
	for _, s := range NewBudget().Extract("file", language, []byte(content)) {
		require.Equal(t, s.Name, content[s.Start:s.End])
		name := s.Name
		if s.Parent != "" {
			name = s.Parent + "." + name
		}
		out = append(out, s.Kind+" "+name)
	}
	return out
}

func TestExtractGo(t *testing.T) {
	src := `package p

const Max = 3
var (
	a, _ = 1, 2
)

type Point struct{ X int }
type ID int
type Reader interface {
	Read(p []byte) (int, error)
	io.Closer
}

func New() *Point { return nil }
func (p *Point) Len() int { return 0 }
func (l List[T]) Get() T { var x T; return x }
`
	assert.Equal(t, []string{
		"constant Max", "variable a", "struct Point", "type ID", "interface Reader", "method Reader.Read",
		"function New", "method Point.Len", "method List.Get",
	}, defs(t, "Go", src))

	// a syntax error keeps the declarations go/parser recovers
	assert.Equal(t, []string{"function Good", "function Bad"}, defs(t, "Go", "package p\nfunc Good() {}\nfunc Bad( {\n"))
	assert.Nil(t, defs(t, "Go", "not go at all {{{"))
}

func TestExtractPython(t *testing.T) {
	src := `"""Module doc.
def not_a_def(): pass
"""
MAX_SIZE = 10
MAX_SIZE == 3
class Store(Base):
    # def commented(self):
    def get(self, key):
        def inner():
            pass
    async def fetch(self):
        text = """
def in_string():
"""

def helper():
    pass
`
	assert.Equal(t, []string{
		"constant MAX_SIZE", "class Store", "method Store.get", "function get.inner", "method Store.fetch", "function helper",
	}, defs(t, "Python", src))
}

func TestExtractJava(t *testing.T) {
	src := `package a.b;
import java.util.List;

/*
 * class NotAClass {
 */
public final class Repo<T> extends Base {
    public static final int LIMIT = 10;
    private final List<T> items;

    public Repo() {
        super();
    }

    @Override
    public <R> List<R> map(Function<T, R> f) {
        return new ArrayList<>();
        if (x) { call(y); }
        String s = compute(x);
    }

    interface Listener {
        void changed(Event e);
    }

    enum Kind { A, B }
}
record Pair(int a, int b) {}
`
	assert.Equal(t, []string{
		"class Repo", "constant Repo.LIMIT", "method Repo.Repo", "method Repo.map", "interface Repo.Listener",
		"method Listener.changed", "enum Repo.Kind", "record Pair",
	}, defs(t, "Java", src))
}

func TestExtractTypeScript(t *testing.T) {
	src := `// function commented() {}
export const LIMIT = 5;
let counter = 0;
export interface Shape {
  area(): number;
}
export type Id = string;
type Box<T> = { value: T };
export enum Color { Red }
declare namespace NS {
}
export default class Circle extends Base implements Shape {
  #radius = 1;
  constructor(r: number) {
    super();
    this.compute(r);
    if (r) {
    }
  }
  async area(): Promise<number> {
    return 1;
  }
}
export async function* items() {}
function plain() {
  const local = 1;
}
`
	assert.Equal(t, []string{
		"constant LIMIT", "variable counter", "interface Shape", "method Shape.area", "type Id", "type Box", "enum Color",
		"namespace NS", "class Circle", "method Circle.constructor", "method Circle.area", "function items", "function plain",
	}, defs(t, "TypeScript", src))
	assert.Equal(t, defs(t, "TypeScript", src), defs(t, "JavaScript", src))
	assert.Equal(t, []string{"function App"}, defs(t, "TSX", "export function App() { return <div/> }\n"))
}

func TestExtractMalformedAndCaps(t *testing.T) {
	assert.Nil(t, NewBudget().Extract("x.rb", "Ruby", []byte("def a\nend\n")), "no extractor")
	for _, lang := range []string{"Go", "Python", "Java", "JavaScript", "TypeScript"} {
		for _, junk := range []string{"", "\x00\xff\xfe{{{(((", strings.Repeat("(", 10000), "class \n def \n function (\n", "\n\n\r\n"} {
			assert.NotPanics(t, func() { NewBudget().Extract("f", lang, []byte(junk)) }, lang)
		}
	}

	// a line over MaxLineBytes (minified code) is skipped
	long := "function a() {}" + strings.Repeat(" ", MaxLineBytes)
	assert.Nil(t, defs(t, "JavaScript", long))
	// but it still opens and closes comments and strings
	pad := strings.Repeat("x", MaxLineBytes)
	assert.Equal(t, []string{"function after"}, defs(t, "JavaScript", "/*\n"+pad+" */\nfunction after() {}\n"))
	assert.Equal(t, []string{"function after"}, defs(t, "JavaScript", "/* "+pad+"\nfunction hidden() {}\n*/\nfunction after() {}\n"))
	assert.Equal(t, []string{"function after"}, defs(t, "Python", "x = \"\"\"\n"+pad+" \"\"\"\ndef after(): pass\n"))
	assert.Equal(t, []string{"function after"}, defs(t, "Python", "x = \"\"\" "+pad+"\ndef hidden(): pass\n\"\"\"\ndef after(): pass\n"))

	// a file the index skips as binary (a NUL byte) gets nothing, and costs no budget
	assert.Nil(t, defs(t, "Python", "def f(): pass\n\x00"))

	// a file over MaxFileBytes gets nothing
	big := "def f():\n    pass\n" + strings.Repeat("#\n", MaxFileBytes/2)
	assert.Nil(t, NewBudget().Extract("f", "Python", []byte(big)))

	// at most MaxSymbolsPerFile per file
	var b strings.Builder
	for i := range MaxSymbolsPerFile + 10 {
		fmt.Fprintf(&b, "def f%d(): pass\n", i)
	}
	assert.Len(t, NewBudget().Extract("f", "Python", []byte(b.String())), MaxSymbolsPerFile)

	// the repository budget: bytes, then time
	budget := NewBudget()
	file := []byte("def f(): pass\n" + strings.Repeat("#", 1<<19))
	n := 0
	for budget.Extract("f", "Python", file) != nil {
		n++
	}
	assert.Equal(t, MaxRepoBytes/len(file), n)
	// only the time inside Extract counts
	budget = NewBudget()
	time.Sleep(50 * time.Millisecond)
	assert.NotNil(t, budget.Extract("f", "Python", []byte("def f(): pass\n")))
	assert.Less(t, budget.spent, 50*time.Millisecond)
	budget.spent = MaxRepoTime
	assert.Nil(t, budget.Extract("f", "Python", []byte("def f(): pass\n")))
}

func TestNormalize(t *testing.T) {
	got := normalize([]Symbol{
		{Name: "b", Start: 10, End: 11},
		{Name: "a", Start: 0, End: 5},
		{Name: "overlap", Start: 3, End: 8},
		{Name: "empty", Start: 6, End: 6},
		{Name: "past", Start: 19, End: 25},
	}, 20)
	assert.Equal(t, []Symbol{{Name: "a", Start: 0, End: 5}, {Name: "b", Start: 10, End: 11}}, got)
}
