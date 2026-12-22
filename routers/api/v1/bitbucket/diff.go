// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"bufio"
	"bytes"
	"cmp"
	gocontext "context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	issues_model "forgejo.org/models/issues"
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
	case "pull":
		return pullRange(ctx)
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
	return mergeBase(ctx, to.ID.String(), from.ID.String()), from.ID.String(), true
}

// mergeBase is the merge base of base and head, base itself when they have none.
func mergeBase(ctx *context.APIContext, base, head string) string {
	if mb, _, err := git.NewCommand(ctx, "merge-base").AddDynamicArguments(base, head).
		RunStdString(&git.RunOpts{Dir: ctx.Repo().GitRepo.Path}); err == nil {
		return strings.TrimSpace(mb)
	}
	return base
}

// pullHead is the head of the pull request of the request: refs/pull/N/head, or with sourceBranch its source branch
// while it is open and the ref is gone. ok false is answered (404 when neither exists).
func pullHead(ctx *context.APIContext, sourceBranch bool) (string, bool) {
	pr := Pull(ctx)
	head, err := ctx.Repo().GitRepo.GetRefCommitID(pr.GetGitRefName())
	if git.IsErrNotExist(err) && sourceBranch && !pr.HasMerged && !pr.Issue.IsClosed &&
		pr.HeadRepoID == pr.BaseRepoID && pr.Flow != issues_model.PullRequestFlowAGit {
		head, err = ctx.Repo().GitRepo.GetBranchCommitID(pr.HeadBranch)
	}
	if git.IsErrNotExist(err) {
		writeNotFound(ctx, exNoSuchCommit, "The commits of this pull request are not available.")
		return "", false
	} else if err != nil {
		serverError(ctx, "GetRefCommitID", err)
		return "", false
	}
	return head, true
}

// pullRange is what the pull request of the request changes: its head (pullHead) from its merge base.
func pullRange(ctx *context.APIContext) (base, head string, ok bool) {
	pr := Pull(ctx)
	head, ok = pullHead(ctx, true)
	if !ok {
		return "", "", false
	}
	if pr.MergeBase != "" {
		return pr.MergeBase, head, true
	}
	to, ok := getCommit(ctx, pr.BaseBranch)
	if !ok {
		return "", "", false
	}
	return mergeBase(ctx, to.ID.String(), head), head, true
}

// diffPaths is the path of a diff endpoint plus its srcPath, so a rename into the path is found.
func diffPaths(ctx *context.APIContext) []string {
	var paths []string
	for _, p := range []string{treePathParam(ctx), ctx.FormString("srcPath")} {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// changeTypes maps git's status letters to Bitbucket's change types.
var changeTypes = map[byte]string{'A': "ADD", 'D': "DELETE", 'M': "MODIFY", 'T': "MODIFY", 'R': "MOVE", 'C': "COPY"}

// readRawDiff reads `git diff --raw -z --no-abbrev` output: the n changes after the first start.
func readRawDiff(r io.Reader, start, n int) ([]*Change, error) {
	br := bufio.NewReader(r)
	field := func() (string, error) {
		s, err := br.ReadString(0)
		if errors.Is(err, io.EOF) && s != "" {
			err = fmt.Errorf("unexpected end of git diff --raw output: %q", s)
		}
		return strings.TrimSuffix(s, "\x00"), err
	}
	// next is a field inside a record, which must be there
	next := func() (string, error) {
		s, err := field()
		if errors.Is(err, io.EOF) {
			err = errors.New("unexpected end of a git diff --raw record")
		}
		return s, err
	}
	changes := []*Change{}
	for i := 0; len(changes) < n; i++ {
		record, err := field()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		meta := strings.Fields(strings.TrimPrefix(record, ":"))
		if len(meta) != 5 || len(meta[4]) == 0 {
			return nil, fmt.Errorf("unexpected git diff --raw record %q", record)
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
		if c.Type == "MOVE" || c.Type == "COPY" {
			src, err := next()
			if err != nil {
				return nil, err
			}
			c.SrcPath = toPath(src)
			if score, err := strconv.Atoi(meta[4][1:]); err == nil {
				c.PercentUnchanged = score
			}
		}
		dst, err := next()
		if err != nil {
			return nil, err
		}
		c.Path = toPath(dst)
		if i >= start {
			changes = append(changes, c)
		}
	}
	return changes, nil
}

// gitStream is the output of a running git command; closing it stops git.
type gitStream struct {
	*io.PipeReader
	cancel gocontext.CancelFunc
}

func (s gitStream) Close() error {
	s.cancel()
	return s.PipeReader.Close()
}

// streamGit runs the command build makes with the context it is given and streams its output, so a caller reads only
// what it needs.
func streamGit(ctx gocontext.Context, dir string, build func(gocontext.Context) *git.Command) io.ReadCloser {
	cmdCtx, cancel := gocontext.WithCancel(ctx)
	cmd := build(cmdCtx)
	pr, pw := io.Pipe()
	go func() {
		_ = pw.CloseWithError(cmd.Run(&git.RunOpts{
			Timeout: time.Duration(setting.Git.Timeout.Default) * time.Second,
			Dir:     dir,
			Stdout:  pw,
		}))
	}()
	return gitStream{PipeReader: pr, cancel: cancel}
}

func listChanges(ctx *context.APIContext, kind string) {
	base, head, ok := commitRange(ctx, kind)
	if !ok {
		return
	}
	start, limit := pageParams(ctx)
	out := streamGit(ctx, ctx.Repo().GitRepo.Path, func(c gocontext.Context) *git.Command {
		return git.NewCommand(c, "diff", "--raw", "-z", "--no-abbrev", "-M").AddDynamicArguments(base, head)
	})
	defer out.Close()
	changes, err := readRawDiff(out, start, limit+1)
	if err != nil {
		serverError(ctx, "git diff --raw", err)
		return
	}
	ctx.JSON(http.StatusOK, newPage(changes, start, limit))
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
	out := &Diffs{FromHash: base, ToHash: head, ContextLines: contextLines, Whitespace: "SHOW", Diffs: []*Diff{}}
	ignoreSpace := strings.EqualFold(ctx.FormString("whitespace"), "ignore-all")
	if ignoreSpace {
		out.Whitespace = "IGNORE_ALL"
	}
	stream := streamGit(ctx, ctx.Repo().GitRepo.Path, func(c gocontext.Context) *git.Command {
		cmd := git.NewCommand(c, "diff", "--src-prefix=\\a/", "--dst-prefix=\\b/", "-M").AddOptionFormat("-U%d", contextLines)
		if ignoreSpace {
			cmd.AddArguments("-w")
		}
		return cmd.AddDynamicArguments(base, head).AddDashesAndList(diffPaths(ctx)...)
	})
	defer stream.Close()
	limited := &diffLimiter{r: bufio.NewReader(stream), maxLines: maxDiffLines, maxFiles: maxDiffFiles}
	parsed, err := gitdiff.ParsePatch(ctx, setting.Git.MaxGitDiffLines, setting.Git.MaxGitDiffLineCharacters, limited)
	if err != nil {
		serverError(ctx, "ParsePatch", err)
		return
	}
	for _, f := range parsed.Files {
		d := toDiff(f)
		out.Truncated = out.Truncated || d.Truncated
		out.Diffs = append(out.Diffs, d)
	}
	if limited.cut {
		out.Truncated = true
		if n := len(out.Diffs); n > 0 && limited.cutInFile {
			out.Diffs[n-1].Truncated = true
		}
	}
	ctx.JSON(http.StatusOK, out)
}

// One diff answer holds at most maxDiffLines lines (Bitbucket's default) of at most maxDiffFiles files.
const (
	maxDiffLines = 10000
	maxDiffFiles = 100
)

// diffLimiter passes a patch through until it holds maxLines lines or the next file would be file maxFiles+1, then
// ends it there (cut), so a huge diff is never read in full.
type diffLimiter struct {
	r                  *bufio.Reader
	maxLines, maxFiles int
	lines, files       int
	cut, cutInFile     bool
	midLine            bool
	pending            []byte
	err                error
}

var diffHead = []byte("diff --git ")

func (l *diffLimiter) Read(p []byte) (int, error) {
	for len(l.pending) == 0 {
		if l.cut {
			return 0, io.EOF
		}
		if l.err != nil {
			return 0, l.err
		}
		chunk, err := l.r.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			l.err = err
		}
		if len(chunk) == 0 {
			continue
		}
		if !l.midLine {
			newFile := bytes.HasPrefix(chunk, diffHead)
			if newFile && l.files >= l.maxFiles || l.lines >= l.maxLines {
				l.cut, l.cutInFile = true, !newFile
				continue
			}
			if newFile {
				l.files++
			}
		}
		l.midLine = chunk[len(chunk)-1] != '\n'
		if !l.midLine {
			l.lines++
		}
		l.pending = append(l.pending[:0], chunk...)
	}
	n := copy(p, l.pending)
	l.pending = l.pending[n:]
	return n, nil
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

// PullDiff answers the diff of the pull request of the request.
func PullDiff(ctx *context.APIContext) { writeDiff(ctx, "pull") }

// PullChanges lists the files the pull request of the request changes.
func PullChanges(ctx *context.APIContext) { listChanges(ctx, "pull") }

// PullCommits lists the commits of the pull request of the request, newest first.
func PullCommits(ctx *context.APIContext) {
	base, head, ok := pullRange(ctx)
	if ok {
		listCommits(ctx, head, base)
	}
}

// CompareDiff answers what `from` changes compared with `to`, optionally of one path.
func CompareDiff(ctx *context.APIContext) { writeDiff(ctx, "compare") }
