// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build loadtest

package codesearch

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/rand"
	"strings"

	"forgejo.org/modules/git"
)

// The corpus is generated from the seed alone: the same flags give the same repositories, files and queries.

// syllables make the vocabulary: words that look like identifiers and appear in no real language list.
var syllables = []string{"ka", "lo", "mi", "ne", "ru", "ta", "vo", "zi", "bel", "dor", "fen", "gar", "hul", "jor", "kesh", "lum", "mar", "nox", "pil", "quo", "ras", "sen", "tor", "ul", "vex", "wen", "yar", "zo"}

type vocabulary struct {
	words []string
}

func newVocabulary(seed int64, n int) *vocabulary {
	r := rand.New(rand.NewSource(seed))
	seen := map[string]bool{}
	words := make([]string, 0, n)
	for len(words) < n {
		var b strings.Builder
		for range 2 + r.Intn(3) {
			b.WriteString(syllables[r.Intn(len(syllables))])
		}
		if w := b.String(); !seen[w] {
			seen[w] = true
			words = append(words, w)
		}
	}
	return &vocabulary{words: words}
}

// words draws words from v with a Zipf distribution: a few words are everywhere, most are rare, as in real code.
type words struct {
	*rand.Rand
	v *vocabulary
	z *rand.Zipf
}

func (v *vocabulary) draw(r *rand.Rand) *words {
	return &words{Rand: r, v: v, z: rand.NewZipf(r, 1.1, 2, uint64(len(v.words)-1))}
}

func (w *words) pick() string { return w.v.words[w.z.Uint64()] }

func (w *words) ident() string {
	s := w.pick()
	for range w.Intn(3) {
		n := w.pick()
		s += strings.ToUpper(n[:1]) + n[1:]
	}
	return s
}

type language struct {
	name, ext string
	weight    int
	lines     []string // %s are identifiers
}

// languages is the mix of files, weighted roughly as on a company's instance.
var languages = []language{
	{"Go", "go", 25, []string{"func %s(%s int) error {", "\t%s := %s(%s)", "\tif err != nil {\n\t\treturn %s\n\t}", "}", "// %s returns the %s of %s", "type %s struct {\n\t%s string\n}"}},
	{"Python", "py", 15, []string{"def %s(%s):", "    %s = %s(%s)", "    return %s", "class %s(%s):", "# %s %s %s", "import %s"}},
	{"JavaScript", "js", 12, []string{"function %s(%s) {", "  const %s = %s(%s);", "  return %s;", "}", "// %s %s %s", "export const %s = () => %s;"}},
	{"TypeScript", "ts", 10, []string{"export function %s(%s: string): %s {", "  let %s = %s(%s);", "  return %s;", "}", "interface %s { %s: number }", "// %s %s"}},
	{"Java", "java", 10, []string{"public class %s {", "    private %s %s;", "    public void %s(%s value) {", "        this.%s = %s;", "    }", "}", "// %s %s %s"}},
	{"C", "c", 6, []string{"int %s(int %s) {", "    %s = %s(%s);", "    return %s;", "}", "/* %s %s */", "#define %s %s"}},
	{"Markdown", "md", 8, []string{"# %s", "The %s handles %s and %s.", "- %s: %s", "See `%s` for %s."}},
	{"YAML", "yaml", 6, []string{"%s:", "  %s: %s", "  - %s", "# %s %s"}},
	{"JSON", "json", 5, []string{"{\"%s\": \"%s\",", " \"%s\": [\"%s\", \"%s\"]}"}},
	{"Shell", "sh", 3, []string{"%s() {", "  %s \"$%s\"", "}", "# %s %s", "export %s=%s"}},
}

var languageWeights = func() (sum int) {
	for _, l := range languages {
		sum += l.weight
	}
	return sum
}()

func pickLanguage(r *rand.Rand) language {
	n := r.Intn(languageWeights)
	for _, l := range languages {
		if n -= l.weight; n < 0 {
			return l
		}
	}
	return languages[0]
}

type corpusFile struct {
	path string
	data []byte
}

// Tokens every query can rely on: ltcorpus is in the README of every repository, the repository and owner tokens in
// the README of each repository.
const corpusToken = "ltcorpus"

func repoToken(i int) string  { return fmt.Sprintf("ltrepo%05d", i) }
func ownerToken(i int) string { return fmt.Sprintf("ltowner%03d", i) }

// maxFileSize is below MAX_FILE_SIZE (1 MiB), so every generated file is indexed.
const maxFileSize = 256 << 10

// generateRepo returns the files of repository i: a README with its tokens, then source files whose number and
// sizes follow a log-normal distribution (median about 2.5 KiB a file, a few large ones).
func generateRepo(seed int64, i, owner, avgFiles int, v *vocabulary) []corpusFile {
	r := v.draw(rand.New(rand.NewSource(seed*1_000_003 + int64(i))))
	files := []corpusFile{{path: "README.md", data: fmt.Appendf(nil, "# Repository %d\n\n%s %s %s\n\nThe %s of %s.\n", i, corpusToken, repoToken(i), ownerToken(owner), r.pick(), r.pick())}}
	n := max(1, min(20*avgFiles, int(float64(avgFiles)*math.Exp(r.NormFloat64()*0.8-0.32))))
	paths := map[string]bool{"README.md": true}
	for len(files) <= n {
		l := pickLanguage(r.Rand)
		p := fmt.Sprintf("%s/%s/%s.%s", r.pick(), r.pick(), r.ident(), l.ext)
		if paths[p] {
			continue
		}
		paths[p] = true
		size := min(maxFileSize, int(2500*math.Exp(r.NormFloat64()*1.1)))
		var b bytes.Buffer
		for b.Len() < size {
			line := l.lines[r.Intn(len(l.lines))]
			args := make([]any, strings.Count(line, "%s"))
			for k := range args {
				args[k] = r.ident()
			}
			fmt.Fprintf(&b, line, args...)
			b.WriteByte('\n')
		}
		files = append(files, corpusFile{path: p, data: b.Bytes()})
	}
	return files
}

// writeGitRepo commits files to branch of the bare repository at repoPath with fast-import: no hooks run, so the
// harness needs no HTTP server, and the indexer reads the result as it reads any pushed repository.
func writeGitRepo(ctx context.Context, repoPath, branch string, files []corpusFile) error {
	var b bytes.Buffer
	for k, f := range files {
		fmt.Fprintf(&b, "blob\nmark :%d\ndata %d\n", k+1, len(f.data))
		b.Write(f.data)
		b.WriteByte('\n')
	}
	msg := "load test corpus"
	fmt.Fprintf(&b, "commit refs/heads/%s\nauthor Load Test <loadtest@example.com> 1767225600 +0000\ncommitter Load Test <loadtest@example.com> 1767225600 +0000\ndata %d\n%s\n", branch, len(msg), msg)
	for k, f := range files {
		fmt.Fprintf(&b, "M 100644 :%d %s\n", k+1, f.path)
	}
	var stderr bytes.Buffer
	if err := git.NewCommand(ctx, "fast-import", "--quiet").Run(&git.RunOpts{Dir: repoPath, Stdin: &b, Stderr: &stderr}); err != nil {
		return fmt.Errorf("fast-import: %w: %s", err, stderr.String())
	}
	return nil
}
