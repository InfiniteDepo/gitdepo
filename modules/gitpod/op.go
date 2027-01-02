// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"

	"github.com/golang-jwt/jwt/v5"
)

// The typed operations a main instance runs in a Git pod (docs/git-pods.md, "The main instances' git work"). Each is
// one function of modules/git with checked arguments: there is no way to run any other git command.
const (
	OpArchive   = "archive"   // git archive of Commit in Format (zip, tar.gz), with the prefix when Prefix
	OpBundle    = "bundle"    // a bundle of the history of Commit (git.Repository.CreateBundle)
	OpRawDiff   = "raw-diff"  // git.GetRawDiff of Commit, Type diff or patch
	OpFile      = "file"      // git.Repository.WriteFile of Path in Commit: its details (with Detail: those of a preview), then its content
	OpBlob      = "blob"      // git.Repository.WriteBlob: the content of the blob whose ID is Commit; with Detail its size first
	OpView      = "view"      // git.Repository.WriteView of Path in Commit: what its page (with Detail: the API) shows, then its content
	OpTree      = "tree"      // git.Repository.WriteTreeList: Limit entries after Skip of the tree (or the commit's tree) Commit, or of Path in the commit; for a file, what it is and its content
	OpPaths     = "paths"     // git.Repository.WritePaths: of each group of Paths, the first one Commit has, with its content
	OpObjects   = "objects"   // git.Repository.WriteObjects: which of the object IDs in Paths the repository has
	OpLockables = "lockables" // git.Repository.WriteLockables: of each of Paths in Commit, whether it is a file and lockable
	OpPullDiff  = "pull-diff" // git.Repository.GetDiffOrPatch from Base to refs/pull/<Pull>/head, Type diff, binary or patch
	OpBlame     = "blame"     // git.Repository.WriteBlame of Path in Commit
	OpCommits   = "commits"   // git.Repository.WriteCommitList: Limit commits after Skip of the history of Commit (see CommitsOp), or those Query finds
)

// Op is one typed operation on a repository folder of a share.
type Op struct {
	Name   string
	Commit string   // a commit ID, full or abbreviated (OpArchive, OpBundle, OpRawDiff)
	Base   string   // a commit ID (OpPullDiff); OpCommits: a commit whose history is left out
	Pull   int64    // a pull request index (OpPullDiff)
	Format string   // zip or tar.gz (OpArchive)
	Type   string   // diff or patch (OpRawDiff); diff, binary or patch (OpPullDiff)
	Path   string   // a path in the tree of Commit (OpFile; OpView, where "" is the root)
	Lang   string   // the language to prefer for a README, such as en-US (OpView)
	Full   bool     // OpView: look for the last commit of every entry, however long it takes; OpTree: with the entries of its folders
	Sorted bool     // OpTree: folders first, then files, each by name, instead of git's order
	Files  bool     // OpTree: only the paths of the files below it, at any depth; OpCommits: with the files each commit changed
	Light  bool     // OpView: a light view (git.Repository.GetView), without the last commits of a folder's entries
	Count  bool     // OpView of the root: with the number of commits in the history of Commit; OpCommits: with how many commits the list has in all
	Detail bool     // OpView: a detailed view (git.Repository.GetView); OpBlob: the size on a line before the content
	Skip   int      // OpTree: how many entries to leave out at the start; OpPaths: how many paths found
	Limit  int      // OpTree: how many entries at most; OpPaths: the size up to which a file comes with its content, 0 for any
	Paths  []string // OpPaths: paths in the tree of Commit in groups, each group ended by ""; OpObjects: object IDs, full or abbreviated
	Exts   []string // OpPaths: the entries of a folder found whose names end in one of these come too
	Fold   int      // OpPaths: in the first Fold groups the last name of a path matches in any case
	Prefix bool     // OpArchive: setting.Repository.PrefixArchiveFiles of the main instance

	History bool   // OpCommits: with the number of commits in the history of Commit
	Follow  bool   // OpCommits: the history of the file Path across its renames
	Renames bool   // OpCommits: with the renames in the oldest commit listed
	Stat    bool   // OpCommits: with the lines each commit added and removed
	Links   bool   // OpCommits: with the words of the commits' messages that are IDs of objects
	Query   string // OpCommits: a search in the commits (git.NewSearchCommitsOptions) instead of a page of the history
	All     bool   // OpCommits: the search looks in every ref

	NoIgnoreRevs bool  // OpBlame: without .git-blame-ignore-revs
	MaxSize      int64 // OpBlame: the size from which a file isn't blamed
	From, To     int   // OpBlame: the lines to blame, 0 for all
}

// BlameOp is the operation that blames treePath in commit.
func BlameOp(commit, treePath string, opts git.BlameOptions) Op {
	return Op{Name: OpBlame, Commit: commit, Path: treePath, NoIgnoreRevs: opts.NoIgnoreRevs, MaxSize: opts.MaxSize, From: opts.From, To: opts.To}
}

// maxListedCommits is how many commits one operation lists at most.
const maxListedCommits = 1000

// maxCommitQuery is how long the search of an OpCommits can be.
const maxCommitQuery = 1024

// CommitsOp is the operation that lists the commits opts ask for.
func CommitsOp(opts git.CommitListOptions) Op {
	return Op{
		Name: OpCommits, Commit: opts.Commit, Base: opts.Not, Path: opts.Path, Follow: opts.Follow, Skip: opts.Skip, Limit: opts.Limit, Count: opts.Count,
		History: opts.History, Renames: opts.Renames, Stat: opts.Stat, Files: opts.Files, Query: opts.Query, All: opts.All, Links: opts.Links,
	}
}

// CommitListOptions are the options of an OpCommits.
func (op Op) CommitListOptions() git.CommitListOptions {
	return git.CommitListOptions{
		Commit: op.Commit, Not: op.Base, Path: op.Path, Follow: op.Follow, Skip: op.Skip, Limit: op.Limit, Count: op.Count,
		History: op.History, Renames: op.Renames, Stat: op.Stat, Files: op.Files, Query: op.Query, All: op.All, Links: op.Links,
	}
}

// BlameOptions are the options of an OpBlame.
func (op Op) BlameOptions() git.BlameOptions {
	return git.BlameOptions{NoIgnoreRevs: op.NoIgnoreRevs, MaxSize: op.MaxSize, From: op.From, To: op.To}
}

// MaxObjects is how many object IDs one operation checks at most.
const MaxObjects = 256

// objectID is what OpObjects takes as an ID: what a rendered text can link as a commit, hex only.
var objectID = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// maxTreeEntries is how many entries of a tree one operation returns at most.
const maxTreeEntries = 100000

// commitID is what an operation takes as a commit: hex only, so it can never be read as an option or a ref.
var commitID = regexp.MustCompile(`^[0-9a-f]{4,64}$`)

// language is what an operation takes as a language: a locale's name.
var language = regexp.MustCompile(`^[A-Za-z0-9]{1,8}(-[A-Za-z0-9]{1,8}){0,3}$`)

// maxPaths is how many paths (and ends of groups) one operation takes.
const maxPaths = 512

// ext is what an operation takes as the end of a file name.
var ext = regexp.MustCompile(`^\.[A-Za-z0-9]{1,16}$`)

// PathsOp is the operation that reads what the commit has of q (see git.PathQuery), without the first skip paths.
func PathsOp(commit string, q git.PathQuery, skip int) Op {
	op := Op{Name: OpPaths, Commit: commit, Exts: q.Exts, Fold: q.Fold, Limit: int(q.Limit), Skip: skip}
	for _, group := range q.Groups {
		op.Paths = append(append(op.Paths, group...), "")
	}
	return op
}

// PathQuery is the query of an OpPaths.
func (op Op) PathQuery() git.PathQuery {
	q := git.PathQuery{Exts: op.Exts, Fold: op.Fold, Limit: int64(op.Limit)}
	var group []string
	for _, p := range op.Paths {
		if p != "" {
			group = append(group, p)
			continue
		}
		q.Groups = append(q.Groups, group)
		group = nil
	}
	return q
}

// ValidLanguage reports whether an operation takes lang as a language.
func ValidLanguage(lang string) bool { return language.MatchString(lang) }

// validPath reports whether p is a path git can have in a tree. It is only looked up in trees and given to git as a
// literal path after "--", so it is never an option, a ref or a pattern.
func validPath(p string) bool {
	return p != "" && len(p) <= 4096 && !strings.Contains(p, "\x00") && p != "." && p == path.Clean(p) &&
		!strings.HasPrefix(p, "/") && p != ".." && !strings.HasPrefix(p, "../")
}

func (op Op) encode() string {
	v := url.Values{"op": {op.Name}}
	set := func(k, s string) {
		if s != "" {
			v.Set(k, s)
		}
	}
	set("commit", op.Commit)
	set("base", op.Base)
	set("format", op.Format)
	set("type", op.Type)
	set("path", op.Path)
	set("lang", op.Lang)
	if op.Full {
		v.Set("full", "1")
	}
	if op.Light {
		v.Set("light", "1")
	}
	if op.Count {
		v.Set("count", "1")
	}
	if op.Detail {
		v.Set("detail", "1")
	}
	if op.Files {
		v.Set("files", "1")
	}
	if op.Sorted {
		v.Set("sorted", "1")
	}
	if op.Fold != 0 {
		v.Set("fold", strconv.Itoa(op.Fold))
	}
	if len(op.Paths) > 0 {
		v["paths"] = op.Paths
	}
	if len(op.Exts) > 0 {
		v["exts"] = op.Exts
	}
	if op.Skip != 0 {
		v.Set("skip", strconv.Itoa(op.Skip))
	}
	if op.Limit != 0 {
		v.Set("limit", strconv.Itoa(op.Limit))
	}
	if op.Pull != 0 {
		v.Set("pull", strconv.FormatInt(op.Pull, 10))
	}
	if op.Prefix {
		v.Set("prefix", "1")
	}
	if op.NoIgnoreRevs {
		v.Set("noignorerevs", "1")
	}
	for k, on := range map[string]bool{"history": op.History, "follow": op.Follow, "renames": op.Renames, "stat": op.Stat, "links": op.Links, "all": op.All} {
		if on {
			v.Set(k, "1")
		}
	}
	set("query", op.Query)
	if op.MaxSize != 0 {
		v.Set("maxsize", strconv.FormatInt(op.MaxSize, 10))
	}
	if op.From != 0 {
		v.Set("from", strconv.Itoa(op.From))
	}
	if op.To != 0 {
		v.Set("to", strconv.Itoa(op.To))
	}
	return v.Encode()
}

// light reports whether op is a read that git answers at once or within about a second: it takes a file slot in the
// pod, and the main instance waits only opAnswerTimeout for its first byte.
func (op Op) light() bool {
	return op.Name == OpFile || op.Name == OpBlob || op.Name == OpPaths || op.Name == OpObjects || op.Name == OpLockables || (op.Name == OpView || op.Name == OpTree) && !op.Full && !op.Detail
}

// opAnswerTimeout is how long Open waits for the answer to a light operation, which comes with its first byte of
// output: a pod that takes the connection and never answers must not hold a page, which reads here instead.
var opAnswerTimeout = 10 * time.Second

// noAnswer has, for a share whose pod gave no answer to a light operation, until when the light operations of this
// process are read here without asking it: a page with many reads would wait for each of them in turn otherwise.
var (
	noAnswer      sync.Map // share → time.Time
	noAnswerPause = 30 * time.Second
)

// Valid reports whether op names a known operation with exactly the arguments it takes, each well-formed.
func (op Op) Valid() bool {
	if op.Path != "" && op.Name != OpFile && op.Name != OpView && op.Name != OpTree && op.Name != OpBlame && op.Name != OpCommits ||
		op.Files && op.Name != OpTree && op.Name != OpCommits || op.Sorted && op.Name != OpTree ||
		(op.NoIgnoreRevs || op.MaxSize != 0 || op.From != 0 || op.To != 0) && op.Name != OpBlame ||
		(op.History || op.Follow || op.Renames || op.Stat || op.Links || op.All || op.Query != "") && op.Name != OpCommits {
		return false
	}
	if op.Name == OpCommits {
		if !commitID.MatchString(op.Commit) || op.Pull != 0 || op.Format != "" || op.Type != "" || op.Prefix || op.Lang != "" || op.Full || op.Light || op.Detail || op.Sorted ||
			len(op.Paths) > 0 || len(op.Exts) > 0 || op.Fold != 0 {
			return false
		}
		if op.Query != "" { // a search: no page, no path
			return len(op.Query) <= maxCommitQuery && !strings.ContainsRune(op.Query, 0) && op.Base == "" && op.Path == "" && op.Skip == 0 && op.Limit == 0 &&
				!op.Count && !op.Follow && !op.Renames
		}
		// Path is a pathspec, as it always was (`*.txt` lists the commits of every such file); one with magic
		// (`:(glob)`, `:!`) is not taken, so the main instance lists those itself.
		return !op.All && (op.Base == "" || commitID.MatchString(op.Base)) && (op.Path == "" || validPath(op.Path) && op.Path[0] != ':') && op.Skip >= 0 && op.Limit > 0 && op.Limit <= maxListedCommits &&
			(op.Path != "" || !op.Follow && !op.Renames) && !(op.Follow && (op.Base != "" || op.Count || op.Renames))
	}
	if op.Lang != "" && op.Name != OpView || op.Full && op.Name != OpView && op.Name != OpTree || op.Light && (op.Name != OpView || op.Full || op.Detail) ||
		op.Count && (op.Name != OpView || op.Path != "" || op.Light || op.Detail) ||
		op.Detail && op.Name != OpView && op.Name != OpBlob && op.Name != OpFile || (op.Skip != 0 || op.Limit != 0) && op.Name != OpTree && op.Name != OpPaths ||
		(len(op.Exts) > 0 || op.Fold != 0) && op.Name != OpPaths || len(op.Paths) > 0 && op.Name != OpPaths && op.Name != OpObjects && op.Name != OpLockables {
		return false
	}
	switch op.Name {
	case OpObjects:
		return len(op.Paths) > 0 && len(op.Paths) <= MaxObjects && !slices.ContainsFunc(op.Paths, func(id string) bool { return !objectID.MatchString(id) }) &&
			op.Commit == "" && op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpLockables:
		return commitID.MatchString(op.Commit) && len(op.Paths) > 0 && len(op.Paths) <= maxPaths && !slices.ContainsFunc(op.Paths, func(p string) bool { return !validPath(p) }) &&
			op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpPaths:
		// every group has a path and an end, and every path is one git can have
		if len(op.Paths) == 0 || len(op.Paths) > maxPaths || op.Paths[len(op.Paths)-1] != "" || len(op.Exts) > 8 {
			return false
		}
		for i, p := range op.Paths {
			if p == "" && (i == 0 || op.Paths[i-1] == "") || p != "" && !validPath(p) {
				return false
			}
		}
		return commitID.MatchString(op.Commit) && !slices.ContainsFunc(op.Exts, func(e string) bool { return !ext.MatchString(e) }) && op.Skip >= 0 && op.Limit >= 0 && op.Fold >= 0 && op.Fold <= len(op.Paths) &&
			op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpTree:
		return commitID.MatchString(op.Commit) && (op.Path == "" || validPath(op.Path)) && !(op.Full && op.Files) && !(op.Sorted && (op.Full || op.Files)) && op.Skip >= 0 && op.Limit > 0 && op.Limit <= maxTreeEntries &&
			op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpView:
		return commitID.MatchString(op.Commit) && (op.Path == "" || validPath(op.Path)) && (op.Lang == "" || ValidLanguage(op.Lang)) &&
			op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpFile:
		return commitID.MatchString(op.Commit) && validPath(op.Path) && op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpBlob:
		return commitID.MatchString(op.Commit) && op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpArchive:
		return commitID.MatchString(op.Commit) && (op.Format == "zip" || op.Format == "tar.gz") &&
			op.Base == "" && op.Pull == 0 && op.Type == ""
	case OpBundle:
		return commitID.MatchString(op.Commit) && op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpRawDiff:
		return commitID.MatchString(op.Commit) && (op.Type == string(git.RawDiffNormal) || op.Type == string(git.RawDiffPatch)) &&
			op.Base == "" && op.Pull == 0 && op.Format == "" && !op.Prefix
	case OpBlame:
		return commitID.MatchString(op.Commit) && validPath(op.Path) && op.MaxSize > 0 && op.From >= 0 && op.To >= 0 && (op.From > 0 || op.To == 0) &&
			op.Base == "" && op.Pull == 0 && op.Format == "" && op.Type == "" && !op.Prefix
	case OpPullDiff:
		return commitID.MatchString(op.Base) && op.Pull > 0 && (op.Type == "diff" || op.Type == "binary" || op.Type == "patch") &&
			op.Commit == "" && op.Format == "" && !op.Prefix
	}
	return false
}

func decodeOp(encoded string) (Op, error) {
	v, err := url.ParseQuery(encoded)
	if err != nil {
		return Op{}, err
	}
	for k, vs := range v {
		if len(vs) != 1 && k != "paths" && k != "exts" {
			return Op{}, fmt.Errorf("repeated %q", k)
		}
	}
	op := Op{Name: v.Get("op"), Commit: v.Get("commit"), Base: v.Get("base"), Format: v.Get("format"), Type: v.Get("type"), Path: v.Get("path"), Lang: v.Get("lang"), Prefix: v.Get("prefix") == "1", Full: v.Get("full") == "1", Detail: v.Get("detail") == "1", Light: v.Get("light") == "1", Count: v.Get("count") == "1", Files: v.Get("files") == "1", Sorted: v.Get("sorted") == "1", Paths: v["paths"], Exts: v["exts"]}
	op.NoIgnoreRevs = v.Get("noignorerevs") == "1"
	op.History = v.Get("history") == "1"
	op.Follow, op.Renames, op.Stat, op.Links, op.All, op.Query = v.Get("follow") == "1", v.Get("renames") == "1", v.Get("stat") == "1", v.Get("links") == "1", v.Get("all") == "1", v.Get("query")
	for k, n := range map[string]*int{"skip": &op.Skip, "limit": &op.Limit, "fold": &op.Fold, "from": &op.From, "to": &op.To} {
		if s := v.Get(k); s != "" {
			if *n, err = strconv.Atoi(s); err != nil {
				return Op{}, err
			}
		}
	}
	for k, n := range map[string]*int64{"pull": &op.Pull, "maxsize": &op.MaxSize} {
		if s := v.Get(k); s != "" {
			if *n, err = strconv.ParseInt(s, 10, 64); err != nil {
				return Op{}, err
			}
		}
	}
	if !op.Valid() || op.encode() != encoded {
		return Op{}, errors.New("invalid operation")
	}
	return op, nil
}

const opAudience = "gitdepo-git-pod-op" // main instance -> Git pod: one typed operation

// NewOpToken returns a token for exactly op on one repository folder of share, valid from now for TokenLifetime.
func NewOpToken(share, folder string, op Op, now time.Time) (string, error) {
	return newToken(claims{
		RegisteredClaims: jwt.RegisteredClaims{Audience: jwt.ClaimStrings{opAudience}, Subject: share},
		Folder:           folder, Service: op.Name, Env: envHash(op.encode()),
	}, now)
}

func verifyOpToken(token, share, folder, encoded string, op Op, now time.Time) (id string, expires time.Time, err error) {
	c, err := verifyToken(token, opAudience, now)
	if err != nil {
		return "", time.Time{}, err
	}
	if c.Subject != share || c.Folder != folder || c.Service != op.Name || c.Env != envHash(encoded) {
		return "", time.Time{}, errors.New("token is for another share, repository or operation")
	}
	return c.ID, c.ExpiresAt.Time, nil
}

const opHeader = "Gitdepo-Op"

// Use routes one operation of share (services/gitpods: modules can't import it, so it sets this): inPod when its Git
// pods take it, after waking them when they are scaled to zero and mayWake; done ends the operation's activity on
// the share. Nil (Git pods code not linked): every operation runs locally.
var Use func(ctx context.Context, share string, mayWake bool) (inPod bool, done func(), err error)

// RunOp runs one of the main instances' own git operations (docs/git-pods.md, "The main instances' git work") on a
// repository folder of share, its wiki when wiki, and writes its output to w. The caller has checked permissions.
// For a routed share (gitpod.Routed: Git pods on and its kind in SHARE_KINDS) whose Git pods are ready (woken first when mayWake), op runs there; otherwise, and when
// the pod can't be reached before any output, local runs it here, writing the same bytes to w.
func RunOp(ctx context.Context, share, folder string, wiki bool, op Op, mayWake bool, w io.Writer, local func() error) error {
	if !Routed(share) || folder == "" || !op.Valid() || Use == nil {
		return local()
	}
	inPod, done, err := Use(ctx, share, mayWake)
	if err != nil {
		log.Warn("Git pods: %s on %s runs here, the share didn't wake: %v", op.Name, share, err)
		inPod = false
	}
	if !inPod {
		done()
		return local()
	}
	if wiki {
		folder = repostorage.WikiPath(folder)
	}
	rc, err := Open(ctx, share, folder, op)
	if errors.Is(err, ErrUnavailable) {
		log.Warn("Git pods: %s on %s runs here: %v", op.Name, share, err)
		done()
		return local()
	}
	defer done() // the operation's activity on the share ends with its output
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(w, rc)
	return err
}

// Open runs op on a repository folder of share in its Git pod and returns its output. Errors come before any
// output: a pod that can't be reached, is busy, refuses the token, lacks the repository or fails before any output
// is ErrUnavailable (the caller runs the operation locally), a commit the pod doesn't find is a git.ErrNotExist. A failure while the output streams is the reader's error at its end, so a
// truncated output is never taken for a whole one.
func Open(ctx context.Context, share, folder string, op Op) (io.ReadCloser, error) {
	if !op.Valid() {
		return nil, fmt.Errorf("invalid git pod operation %+v", op)
	}
	token, err := NewOpToken(share, folder, op, time.Now())
	if err != nil {
		return nil, err
	}
	if until, ok := noAnswer.Load(share); ok && op.light() {
		if time.Now().Before(until.(time.Time)) {
			return nil, fmt.Errorf("%w: gave no answer lately", ErrUnavailable)
		}
		noAnswer.Delete(share)
	}
	callCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(opAnswerTimeout, cancel)
	if !op.light() {
		timer.Stop()
	}
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, Address(share)+"/op?"+url.Values{"folder": {folder}}.Encode(), http.NoBody)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(opHeader, op.encode())
	resp, err := transport.RoundTrip(req)
	if op.light() && !timer.Stop() && ctx.Err() == nil { // the timeout cancelled the call, also one answered at that moment
		if err == nil {
			resp.Body.Close()
		}
		noAnswer.Store(share, time.Now().Add(noAnswerPause))
		return nil, fmt.Errorf("%w: no answer within %s", ErrUnavailable, opAnswerTimeout)
	}
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode == http.StatusOK {
		return &opReader{body: resp.Body, resp: resp, op: op.Name, share: share, cancel: cancel}, nil
	}
	defer cancel()
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	switch {
	case resp.StatusCode == http.StatusNotFound: // only for a commit (or pull request ref) the repository lacks
		return nil, git.ErrNotExist{ID: op.Commit + op.Base, RelPath: op.Path}
	case resp.StatusCode == http.StatusServiceUnavailable: // busy or starting
		return nil, fmt.Errorf("%w: %s", ErrUnavailable, msg)
	case resp.StatusCode == http.StatusBadRequest, resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusMisdirectedRequest, resp.StatusCode >= 500:
		// an operation the pod doesn't know (a pod of an older version: the main instance has checked it itself), a
		// refused token (another share key), a repository the pod doesn't have or a failure before any output: the
		// main instance can still run it, but something is wrong with the pod
		log.Error("Git pod %s answered %d to %s: %s", share, resp.StatusCode, op.Name, msg)
		return nil, fmt.Errorf("%w: answered %d", ErrUnavailable, resp.StatusCode)
	}
	return nil, fmt.Errorf("git pod %s answered %d to %s: %s", share, resp.StatusCode, op.Name, msg)
}

type opReader struct {
	body      io.ReadCloser
	resp      *http.Response
	op, share string
	cancel    context.CancelFunc
}

func (r *opReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if err == io.EOF {
		// the pod sends the result after the output, as a trailer
		if e := r.resp.Trailer.Get(errorTrailer); e != "" {
			return n, fmt.Errorf("%s in pod %s: %s", r.op, r.share, e)
		}
	}
	return n, err
}

func (r *opReader) Close() error {
	defer r.cancel()
	return r.body.Close()
}

// lazyWriter answers 200 only with the first byte of output, so an error before it can still get its own status.
type lazyWriter struct {
	w       http.ResponseWriter
	started bool
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		l.w.Header().Set("Trailer", errorTrailer)
		l.w.Header().Set("Content-Type", "application/octet-stream")
		l.w.WriteHeader(http.StatusOK)
	}
	return l.w.Write(p)
}

// opSlots limit how many operations run at once; the main instance runs any more itself. File reads are light and as
// slow as their client, so they don't take the slots of archives and diffs; a full view walks the history for as long
// as it takes, so it does.
type opSlots struct{ heavy, files chan struct{} }

// filesPerOperation is how many file reads run at once for each of [git_pods] MAX_OPERATIONS.
const filesPerOperation = 8

func newOpSlots(operations int) opSlots {
	return opSlots{heavy: make(chan struct{}, operations), files: make(chan struct{}, operations*filesPerOperation)}
}

func serveOp(w http.ResponseWriter, r *http.Request, share string, used *usedTokens, limits opSlots) {
	folder := r.URL.Query().Get("folder")
	encoded := r.Header.Get(opHeader)
	op, err := decodeOp(encoded)
	if err != nil || !repostorage.ValidFolder(folder) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	slots := limits.heavy
	if op.light() {
		slots = limits.files
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	now := time.Now()
	id, expires, err := verifyOpToken(token, share, folder, encoded, op, now)
	if err == nil && !used.use(id, expires, now) {
		err = errors.New("token used before")
	}
	if err != nil {
		log.Warn("Git pod %s: refused %s on %s: %v", share, op.Name, folder, err)
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	gitRepo, err := git.OpenRepository(r.Context(), repostorage.Path(share, folder))
	if err != nil {
		// not a 404, which means a missing commit: the main instance runs the operation itself
		log.Error("Git pod %s: %s: %v", share, folder, err)
		http.Error(w, "repository not on this pod", http.StatusMisdirectedRequest)
		return
	}
	defer gitRepo.Close()

	out := &lazyWriter{w: w}
	err = runOp(r.Context(), gitRepo, op, out)
	switch {
	case err == nil && !out.started:
		w.WriteHeader(http.StatusOK) // an empty output, such as the diff of an empty commit
	case err == nil:
	case out.started:
		if !git.IsErrCanceledOrKilled(err) {
			log.Error("Git pod %s: %s in %s: %v", share, op.Name, folder, err)
		}
		w.Header().Set(errorTrailer, "git failed")
	case git.IsErrNotExist(err):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		log.Error("Git pod %s: %s in %s: %v", share, op.Name, folder, err)
		http.Error(w, "git failed", http.StatusInternalServerError)
	}
}

// runOp runs op with the same function of modules/git as the main instances, so the output is the same.
func runOp(ctx context.Context, repo *git.Repository, op Op, w io.Writer) error {
	switch op.Name {
	case OpArchive:
		return repo.CreateArchive(ctx, git.ToArchiveType(op.Format), w, op.Prefix, op.Commit)
	case OpBundle:
		return repo.CreateBundle(ctx, op.Commit, w)
	case OpRawDiff:
		return git.GetRawDiff(repo, op.Commit, git.RawDiffType(op.Type), w)
	case OpFile:
		return repo.WriteFile(op.Commit, op.Path, op.Detail, w)
	case OpBlob:
		if op.Detail {
			return repo.WriteSizedBlob(op.Commit, w)
		}
		return repo.WriteBlob(op.Commit, w)
	case OpView:
		return repo.WriteView(ctx, op.Commit, op.Path, op.Lang, op.Full, op.Detail, op.Light, op.Count, w)
	case OpTree:
		return repo.WriteTreeList(op.Commit, op.Path, op.Full, op.Files, op.Sorted, op.Skip, op.Limit, w)
	case OpPaths:
		return repo.WritePaths(op.Commit, op.PathQuery(), op.Skip, w)
	case OpObjects:
		return repo.WriteObjects(op.Paths, w)
	case OpLockables:
		return repo.WriteLockables(op.Commit, op.Paths, w)
	case OpBlame:
		return repo.WriteBlame(ctx, op.Commit, op.Path, op.BlameOptions(), w)
	case OpCommits:
		return repo.WriteCommitList(ctx, op.CommitListOptions(), w)
	case OpPullDiff:
		return repo.GetDiffOrPatch(op.Base, fmt.Sprintf("refs/pull/%d/head", op.Pull), w, op.Type == "patch", op.Type == "binary")
	}
	return errors.New("unknown operation")
}
