// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"cmp"
	gocontext "context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/services/context"
	"forgejo.org/services/gitdiff"
)

// defaultContextLines is Bitbucket's default context around changed lines; maxContextLines caps what a request asks.
const (
	defaultContextLines = 10
	maxContextLines     = 1000
)

// Change is Bitbucket's RestChange.
type Change struct {
	ContentID        string `json:"contentId"`
	FromContentID    string `json:"fromContentId"`
	Path             *Path  `json:"path"`
	SrcPath          *Path  `json:"srcPath,omitempty"`
	Executable       bool   `json:"executable"`
	SrcExecutable    bool   `json:"srcExecutable"`
	PercentUnchanged int    `json:"percentUnchanged"`
	Type             string `json:"type"`
	NodeType         string `json:"nodeType"`
}

// DiffLine is Bitbucket's RestDiffLine.
type DiffLine struct {
	Source      int    `json:"source"`
	Destination int    `json:"destination"`
	Line        string `json:"line"`
	Truncated   bool   `json:"truncated"`
}

// DiffSegment is Bitbucket's RestDiffSegment.
type DiffSegment struct {
	Type      string      `json:"type"`
	Lines     []*DiffLine `json:"lines"`
	Truncated bool        `json:"truncated"`
}

// DiffHunk is Bitbucket's RestDiffHunk.
type DiffHunk struct {
	Context         string         `json:"context,omitempty"`
	SourceLine      int            `json:"sourceLine"`
	SourceSpan      int            `json:"sourceSpan"`
	DestinationLine int            `json:"destinationLine"`
	DestinationSpan int            `json:"destinationSpan"`
	Segments        []*DiffSegment `json:"segments"`
	Truncated       bool           `json:"truncated"`
}

// Diff is Bitbucket's RestDiff.
type Diff struct {
	Source      *Path       `json:"source,omitempty"`      // none for an added file
	Destination *Path       `json:"destination,omitempty"` // none for a deleted file
	Binary      bool        `json:"binary,omitempty"`
	Hunks       []*DiffHunk `json:"hunks,omitempty"`
	Truncated   bool        `json:"truncated"`
}

// Diffs is the answer of Bitbucket's diff endpoints.
type Diffs struct {
	FromHash     string  `json:"fromHash"`
	ToHash       string  `json:"toHash"`
	ContextLines int     `json:"contextLines"`
	Whitespace   string  `json:"whitespace"`
	Diffs        []*Diff `json:"diffs"`
	Truncated    bool    `json:"truncated"`
}

// commitBase is the base a commit is compared with: `since` if given, else its first parent, else (a root commit) the
// empty tree. ok false is answered.
func commitBase(ctx *context.APIContext, head *git.Commit, since string) (string, bool) {
	if since != "" {
		base, ok := getCommit(ctx, since)
		if !ok {
			return "", false
		}
		return base.ID.String(), true
	}
	if head.ParentCount() == 0 {
		return git.ObjectFormatFromName(ctx.Repo().Repository.ObjectFormatName).EmptyTree().String(), true
	}
	parent, err := head.ParentID(0)
	if err != nil {
		serverError(ctx, "ParentID", err)
		return "", false
	}
	return parent.String(), true
}

// requiredCommit resolves a required parameter naming a commit.
func requiredCommit(ctx *context.APIContext, name string) (*git.Commit, bool) {
	rev := ctx.FormString(name)
	if rev == "" {
		ctx.Error(http.StatusBadRequest, "", name+" is required.")
		return nil, false
	}
	return getCommit(ctx, rev)
}

// commitRange resolves the base and head of the commit, repository and compare endpoints. Compare shows what `from`
// adds to `to` (the default branch by default): from the merge base of the two.
func commitRange(ctx *context.APIContext, kind string) (base, head string, ok bool) {
	switch kind {
	case "commit", "repo":
		var c *git.Commit
		if kind == "commit" {
			c, ok = getCommit(ctx, ctx.Params("commitId"))
		} else {
			c, ok = requiredCommit(ctx, "until")
		}
		if !ok {
			return "", "", false
		}
		base, ok = commitBase(ctx, c, ctx.FormString("since"))
		return base, c.ID.String(), ok
	}
	if r := ctx.FormString("fromRepo"); r != "" {
		ctx.Error(http.StatusBadRequest, "", "fromRepo is not supported: compare commits of one repository.")
		return "", "", false
	}
	from, ok := requiredCommit(ctx, "from")
	if !ok {
		return "", "", false
	}
	toRev := ctx.FormString("to")
	if toRev == "" {
		toRev = ctx.Repo().Repository.DefaultBranch
	}
	to, ok := getCommit(ctx, toRev)
	if !ok {
		return "", "", false
	}
	base = to.ID.String()
	if mb, _, err := git.NewCommand(ctx, "merge-base").AddDynamicArguments(base, from.ID.String()).
		RunStdString(&git.RunOpts{Dir: ctx.Repo().GitRepo.Path}); err == nil {
		base = strings.TrimSpace(mb)
	}
	return base, from.ID.String(), true
}

// diffPaths is the path of a diff endpoint plus its srcPath, so a rename into the path is found.
func diffPaths(ctx *context.APIContext) []string {
	var paths []string
	for _, p := range []string{strings.Trim(ctx.Params("*"), "/"), ctx.FormString("srcPath")} {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// changeTypes maps git's status letters to Bitbucket's change types.
var changeTypes = map[byte]string{'A': "ADD", 'D': "DELETE", 'M': "MODIFY", 'T': "MODIFY", 'R': "MOVE", 'C': "COPY"}

// parseRawDiff reads `git diff --raw -z --no-abbrev` output.
func parseRawDiff(out string) ([]*Change, error) {
	changes := []*Change{}
	if out == "" {
		return changes, nil
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for i := 0; i < len(fields); {
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) != 5 || len(meta[4]) == 0 || i+1 >= len(fields) {
			return nil, fmt.Errorf("unexpected git diff --raw record %q", fields[i])
		}
		c := &Change{
			FromContentID:    meta[2],
			ContentID:        meta[3],
			SrcExecutable:    meta[0] == "100755",
			Executable:       meta[1] == "100755",
			PercentUnchanged: -1,
			Type:             changeTypes[meta[4][0]],
			NodeType:         "FILE",
		}
		if c.Type == "" {
			c.Type = "UNKNOWN"
		}
		if meta[0] == "160000" || meta[1] == "160000" {
			c.NodeType = "SUBMODULE"
		}
		i++
		if c.Type == "MOVE" || c.Type == "COPY" {
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("unexpected git diff --raw record %q", meta)
			}
			c.SrcPath = toPath(fields[i])
			if score, err := strconv.Atoi(meta[4][1:]); err == nil {
				c.PercentUnchanged = score
			}
			i++
		}
		c.Path = toPath(fields[i])
		i++
		changes = append(changes, c)
	}
	return changes, nil
}

func listChanges(ctx *context.APIContext, kind string) {
	base, head, ok := commitRange(ctx, kind)
	if !ok {
		return
	}
	cmd := git.NewCommand(ctx, "diff", "--raw", "-z", "--no-abbrev", "-M").AddDynamicArguments(base, head)
	if p := strings.Trim(ctx.Params("*"), "/"); p != "" {
		cmd.AddDashesAndList(p)
	}
	stdout, _, err := cmd.RunStdString(&git.RunOpts{Dir: ctx.Repo().GitRepo.Path})
	if err != nil {
		serverError(ctx, "git diff --raw", err)
		return
	}
	changes, parseErr := parseRawDiff(stdout)
	if parseErr != nil {
		serverError(ctx, "parseRawDiff", parseErr)
		return
	}
	start, limit := pageParams(ctx)
	start = min(start, len(changes))
	ctx.JSON(http.StatusOK, newPage(changes[start:min(len(changes), start+limit+1)], start, limit))
}

// CommitChanges lists the files a commit changes (compared with `since`, by default its first parent).
func CommitChanges(ctx *context.APIContext) { listChanges(ctx, "commit") }

// RepoChanges lists the files changed between `since` and `until`.
func RepoChanges(ctx *context.APIContext) { listChanges(ctx, "repo") }

// CompareChanges lists the files `from` changes compared with `to`.
func CompareChanges(ctx *context.APIContext) { listChanges(ctx, "compare") }

// CompareCommits lists the commits reachable from `from` and not from `to`.
func CompareCommits(ctx *context.APIContext) {
	if r := ctx.FormString("fromRepo"); r != "" {
		ctx.Error(http.StatusBadRequest, "", "fromRepo is not supported: compare commits of one repository.")
		return
	}
	from := ctx.FormString("from")
	if from == "" {
		ctx.Error(http.StatusBadRequest, "", "from is required.")
		return
	}
	to := ctx.FormString("to")
	if to == "" {
		to = ctx.Repo().Repository.DefaultBranch
	}
	listCommits(ctx, from, to)
}

func writeDiff(ctx *context.APIContext, kind string) {
	base, head, ok := commitRange(ctx, kind)
	if !ok {
		return
	}
	contextLines := defaultContextLines
	if s := ctx.FormString("contextLines"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			contextLines = min(n, maxContextLines)
		}
	}
	cmdCtx, cancel := gocontext.WithCancel(ctx)
	defer cancel()
	out := &Diffs{FromHash: base, ToHash: head, ContextLines: contextLines, Whitespace: "SHOW", Diffs: []*Diff{}}
	cmd := git.NewCommand(cmdCtx, "diff", "--src-prefix=\\a/", "--dst-prefix=\\b/", "-M").AddOptionFormat("-U%d", contextLines)
	if strings.EqualFold(ctx.FormString("whitespace"), "ignore-all") {
		cmd.AddArguments("-w")
		out.Whitespace = "IGNORE_ALL"
	}
	cmd.AddDynamicArguments(base, head).AddDashesAndList(diffPaths(ctx)...)

	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		err := cmd.Run(&git.RunOpts{
			Timeout: time.Duration(setting.Git.Timeout.Default) * time.Second,
			Dir:     ctx.Repo().GitRepo.Path,
			Stdout:  pw,
		})
		_ = pw.CloseWithError(err)
	}()
	parsed, err := gitdiff.ParsePatch(cmdCtx, setting.Git.MaxGitDiffLines, setting.Git.MaxGitDiffLineCharacters, pr)
	if err != nil {
		serverError(ctx, "ParsePatch", err)
		return
	}
	for _, f := range parsed.Files {
		d := toDiff(f)
		out.Truncated = out.Truncated || d.Truncated
		out.Diffs = append(out.Diffs, d)
	}
	ctx.JSON(http.StatusOK, out)
}

var segmentTypes = map[gitdiff.DiffLineType]string{
	gitdiff.DiffLinePlain: "CONTEXT",
	gitdiff.DiffLineAdd:   "ADDED",
	gitdiff.DiffLineDel:   "REMOVED",
}

// toDiff converts one file of a parsed diff. Every line carries its position on both sides, as Bitbucket's do: an
// added line the source line it comes before, a removed line the destination line it would have been.
func toDiff(f *gitdiff.DiffFile) *Diff {
	d := &Diff{Binary: f.IsBin, Truncated: f.IsIncomplete}
	if !f.IsCreated {
		d.Source = toPath(cmp.Or(f.OldName, f.Name))
	}
	if !f.IsDeleted {
		d.Destination = toPath(f.Name)
	}
	if f.IsBin {
		return d
	}
	for _, s := range f.Sections {
		h := &DiffHunk{Segments: []*DiffSegment{}, Truncated: f.IsIncomplete}
		src, dst := 1, 1
		for _, l := range s.Lines {
			if l.Type == gitdiff.DiffLineSection {
				if info := l.SectionInfo; info != nil {
					src, dst = info.LeftIdx, info.RightIdx
					h.SourceLine, h.SourceSpan = info.LeftIdx, info.LeftHunkSize
					h.DestinationLine, h.DestinationSpan = info.RightIdx, info.RightHunkSize
				}
				if _, rest, found := strings.Cut(strings.TrimPrefix(l.Content, "@@"), "@@"); found {
					h.Context = strings.TrimSpace(rest)
				}
				continue
			}
			typ := segmentTypes[l.Type]
			if typ == "" {
				continue
			}
			if n := len(h.Segments); n == 0 || h.Segments[n-1].Type != typ {
				h.Segments = append(h.Segments, &DiffSegment{Type: typ, Lines: []*DiffLine{}})
			}
			text := l.Content
			if text != "" {
				text = text[1:]
			}
			seg := h.Segments[len(h.Segments)-1]
			seg.Lines = append(seg.Lines, &DiffLine{Source: src, Destination: dst, Line: text})
			switch typ {
			case "CONTEXT":
				src++
				dst++
			case "ADDED":
				dst++
			case "REMOVED":
				src++
			}
		}
		d.Hunks = append(d.Hunks, h)
	}
	return d
}

// CommitDiff answers the diff of a commit (compared with `since`, by default its first parent), optionally of one path.
func CommitDiff(ctx *context.APIContext) { writeDiff(ctx, "commit") }

// RepoDiff answers the diff between `since` and `until`, optionally of one path.
func RepoDiff(ctx *context.APIContext) { writeDiff(ctx, "repo") }

// CompareDiff answers what `from` changes compared with `to`, optionally of one path.
func CompareDiff(ctx *context.APIContext) { writeDiff(ctx, "compare") }
