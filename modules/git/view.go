// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bufio"
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
)

// The kinds of View.
const (
	ViewTree      = "tree"      // a folder
	ViewFile      = "file"      // a file or a symbolic link
	ViewSubmodule = "submodule" // a submodule
)

// viewCommitsTimeout is how long a view that isn't full looks for the last commits of a folder's entries.
const viewCommitsTimeout = time.Second

// View is what a page of the code shows of a path in a commit: for a folder its entries, the last commit of each
// and the files that can be its README. A complete one never changes for a commit ID and a path.
type View struct {
	Kind     string
	Entries  []*ViewEntry  // of a folder, folders first, in natural order
	Latest   string        // the ID of the last commit that changed the folder, "" when not found in time
	Complete bool          // Latest and every entry's commit were found in time
	Readmes  []*ViewReadme // what can be the README of a folder: see Readme
	URL      string        // of a submodule
	File     *ViewFileInfo // of a file
	Self     *ViewEntry    // of a detailed view: the entry of the path itself, with the last commit that changed it
	Commits  int64         // how many commits the history of the commit has, when WriteView was asked to count them
	// Raw has the commits by ID, as git stores them: the one of Latest whole, of those of the entries what a list
	// shows (the committer with the date and the first line of the message). Set by WriteView for ReadView.
	Raw map[string][]byte

	commits map[string]*Commit
}

// ViewEntry is an entry of a folder.
type ViewEntry struct {
	Name      string
	Mode      EntryMode
	ID        string
	Commit    string // the ID of the last commit that changed it, "" when not found in time
	Jump      string // of a folder: its path through the folders that hold nothing but one folder
	LinkToDir bool   // a symbolic link to a folder
	URL       string // of a submodule
	Size      int64  // in a detailed view: of a file or a symbolic link
	Target    string // in a detailed view: of a symbolic link, as it is written in the link
}

// ViewReadme is a file that can be the README of a folder, by its name. The file to show is the blob ID, which a
// symbolic link points to.
type ViewReadme struct {
	Dir    string // the well-known folder it is in (docs, .forgejo, .gitea, .github), "" for the folder itself
	Name   string
	Link   bool   // Name is a symbolic link
	Broken bool   // a symbolic link that doesn't lead to a file: never the README
	Target string // the name of the file
	ID     string // of its blob
	Size   int64
}

// ViewFileInfo is what the page of a file shows of it, apart from its content.
type ViewFileInfo struct {
	Mode      EntryMode
	ID        string // of its blob
	Size      int64
	Target    string // of a symbolic link that leads to something: the path of that
	Vendored  bool   // the attribute linguist-vendored
	Generated bool   // the attribute linguist-generated
	Language  string // the attribute linguist-language or gitlab-language, without its options
}

// IsLink reports whether the file is a symbolic link.
func (f *ViewFileInfo) IsLink() bool { return f.Mode == EntryModeSymlink }

// IsExecutable reports whether the file can be run.
func (f *ViewFileInfo) IsExecutable() bool { return f.Mode == EntryModeExec }

// IsDir reports whether the entry is a folder.
func (e *ViewEntry) IsDir() bool { return e.Mode == EntryModeTree }

// IsSubmodule reports whether the entry is a submodule.
func (e *ViewEntry) IsSubmodule() bool { return e.Mode == EntryModeCommit }

// IsLink reports whether the entry is a symbolic link.
func (e *ViewEntry) IsLink() bool { return e.Mode == EntryModeSymlink }

// Icon returns the octicon of the entry.
func (e *ViewEntry) Icon() string {
	switch {
	case e.LinkToDir:
		return "file-directory-symlink"
	case e.IsLink():
		return "file-symlink-file"
	case e.IsDir():
		return "file-directory-fill"
	case e.IsSubmodule():
		return "file-submodule"
	case IsCitationFile(e.Name):
		return "cross-reference"
	}
	return "file"
}

// IsCitationFile reports whether a file of this name says how to cite the repository.
func IsCitationFile(name string) bool { return name == "CITATION.cff" || name == "CITATION.bib" }

// RefURL returns the link to the repository of a submodule, "" when it has none.
func (e *ViewEntry) RefURL(repoURL string) string {
	return Submodule{URL: e.URL}.ResolveUpstreamURL(repoURL)
}

// Commit returns a commit of the view by its ID, nil when it has none.
func (v *View) Commit(id string) *Commit { return v.commits[id] }

// GetView returns the view of treePath ("" for the root) in a commit, and ErrNotExist when the commit has no such
// path. Unless full, the last commits of the entries are only looked for during viewCommitsTimeout. A detailed view
// is what the API shows of a path: it is full, has Self and the size and link target of every entry, and leaves out
// what only a page shows (a folder's READMEs, a file's attributes). A light view of a folder has no last commits at
// all (it is never Complete), so reading it doesn't depend on the length of the history: for a reader that only wants
// the folder's README, such as a profile page.
func (repo *Repository) GetView(ctx context.Context, commitID, treePath string, full, detailed, light bool) (*View, error) {
	commit, err := repo.GetCommit(commitID)
	if err != nil {
		return nil, err
	}
	entry, err := commit.GetTreeEntryByPath(treePath)
	if err != nil {
		return nil, err
	}
	var self *ViewEntry
	if detailed {
		full = true
		if self, err = detailedEntry(entry); err != nil {
			return nil, err
		}
	}
	if entry.IsSubmodule() {
		submodule, err := commit.GetSubmodule(treePath, entry)
		if err != nil {
			return nil, err
		}
		view := &View{Kind: ViewSubmodule, URL: submodule.URL}
		if detailed {
			latest, err := commit.GetCommitByPath(treePath)
			if err != nil {
				return nil, err
			}
			self.Commit, self.URL = latest.ID.String(), submodule.URL
			view.Self, view.commits = self, map[string]*Commit{self.Commit: latest}
		}
		return view, nil
	}
	if !entry.IsDir() {
		return repo.fileView(commit, treePath, entry, self)
	}
	tree, err := commit.SubTree(treePath)
	if err != nil {
		return nil, err
	}
	entries, err := tree.ListEntries()
	if err != nil {
		return nil, err
	}
	entries.CustomSort(util.NaturalSortLess)

	infoCtx := ctx
	if !full {
		var cancel context.CancelFunc
		infoCtx, cancel = context.WithTimeout(ctx, viewCommitsTimeout)
		defer cancel()
	}
	var infos []CommitInfo
	var latest *Commit
	if light && !detailed {
		infos = make([]CommitInfo, len(entries))
		for i, e := range entries {
			infos[i].Entry = e
		}
	} else if infos, latest, err = entries.GetCommitsInfo(infoCtx, commit, treePath); err != nil {
		return nil, err
	}

	view := &View{Kind: ViewTree, Entries: make([]*ViewEntry, len(infos)), Complete: latest != nil, Self: self, commits: map[string]*Commit{}}
	if latest != nil {
		view.Latest = latest.ID.String()
		view.commits[view.Latest] = latest
	}
	if detailed {
		self.Commit = view.Latest
	}
	for i, info := range infos {
		e := &ViewEntry{Name: info.Entry.Name(), Mode: info.Entry.Mode(), ID: info.Entry.ID.String()}
		if detailed {
			if e, err = detailedEntry(info.Entry); err != nil {
				return nil, err
			}
		}
		e.URL = info.Submodule.URL
		if info.Commit != nil {
			e.Commit = info.Commit.ID.String()
			view.commits[e.Commit] = info.Commit
		} else {
			view.Complete = false
		}
		switch {
		case e.IsDir():
			e.Jump = info.Entry.GetSubJumpablePathName()
		case e.IsLink():
			target, err := info.Entry.FollowLink()
			e.LinkToDir = err == nil && target.IsDir()
		}
		view.Entries[i] = e
	}

	if detailed {
		return view, nil
	}
	readmes, err := findReadmes(entries, true, treePath == "")
	if err != nil {
		return nil, err
	}
	for _, readme := range readmes {
		r := &ViewReadme{Dir: readme.dir, Name: readme.Name(), Link: readme.IsLink(), Broken: readme.target == nil}
		if readme.target != nil {
			target := readme.target.Blob()
			r.Target, r.ID, r.Size = target.Name(), target.ID.String(), target.Size()
		}
		view.Readmes = append(view.Readmes, r)
	}
	return view, nil
}

// detailedEntry returns what a detailed view has of an entry, without the last commit that changed it.
func detailedEntry(entry *TreeEntry) (*ViewEntry, error) {
	e := &ViewEntry{Name: entry.Name(), Mode: entry.Mode(), ID: entry.ID.String(), Size: entry.Size()}
	if entry.IsLink() {
		var err error
		if e.Target, err = entry.LinkTarget(); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// fileView returns the view of the file entry at treePath in commit, a detailed one when self is set.
func (repo *Repository) fileView(commit *Commit, treePath string, entry *TreeEntry, self *ViewEntry) (*View, error) {
	latest, err := commit.GetCommitByPath(treePath)
	if err != nil {
		return nil, err
	}
	blob := entry.Blob()
	file := &ViewFileInfo{Mode: entry.Mode(), ID: blob.ID.String(), Size: blob.Size()}
	if entry.IsLink() {
		// a link that leads nowhere is still a file to show
		if target, err := entry.FollowLinks(); err == nil {
			file.Target, _ = target.Path()
		}
	}
	id := latest.ID.String()
	view := &View{Kind: ViewFile, File: file, Latest: id, Complete: true, Self: self, commits: map[string]*Commit{id: latest}}
	if self != nil {
		self.Commit = id
		return view, nil
	}
	attrs, err := repo.GitAttributes(commit.ID.String(), treePath, "linguist-vendored", "linguist-generated", "linguist-language", "gitlab-language")
	if err != nil {
		log.Error("GitAttributes(%s, %s) failed: %v", commit.ID, treePath, err)
	} else {
		file.Vendored = attrs["linguist-vendored"].Bool().ValueOrZeroValue()
		file.Generated = attrs["linguist-generated"].Bool().ValueOrZeroValue()
		if file.Language = attrs["linguist-language"].Prefix(); !attrs["linguist-language"].IsSpecified() {
			file.Language = attrs["gitlab-language"].Prefix()
		}
	}
	return view, nil
}

// ContentID returns the ID of the blob that follows the view in WriteView's output for a reader of language lang:
// the file, or the README of a folder. It is "" when nothing follows.
func (v *View) ContentID(lang string) string {
	if v.File != nil {
		return v.File.ID
	}
	if readme := v.Readme(lang); readme != nil {
		return readme.ID
	}
	return ""
}

// Readme returns the README of a folder for a reader of language lang, nil when it has none.
func (v *View) Readme(lang string) *ViewReadme {
	return pickReadme(v.Readmes, ReadmeExtensions(lang))
}

// WriteView writes the view of treePath in a commit to w: the length of the encoded View on a line, the View (see
// DecodeView), then the content of the file, or of a folder's README for a reader of language lang if it has one. Names and messages are
// kept as git has them, also those that aren't UTF-8.
// With count it also counts the commits in the history of the commit (View.Commits), which the home page shows and
// whose reader may have no repository to count in.
func (repo *Repository) WriteView(ctx context.Context, commitID, treePath, lang string, full, detailed, light, count bool, w io.Writer) error {
	view, err := repo.GetView(ctx, commitID, treePath, full, detailed, light)
	if err != nil {
		return err
	}
	if count {
		if view.Commits, err = CommitsCount(ctx, CommitsCountOptions{RepoPath: repo.Path, Revision: []string{commitID}}); err != nil {
			return err
		}
	}
	if len(view.commits) > 0 {
		if view.Raw, err = repo.rawCommits(ctx, slices.Collect(maps.Keys(view.commits))); err != nil {
			return err
		}
		for id, raw := range view.Raw {
			if id != view.Latest {
				view.Raw[id] = listedCommit(raw)
			}
		}
	}
	if err := writeSized(w, view); err != nil {
		return err
	}
	if id := view.ContentID(lang); id != "" {
		return repo.WriteBlob(id, w)
	}
	return nil
}

// listedCommit returns of a commit as git stores it what a list of files shows: its committer with the date, and the
// first line of its message.
func listedCommit(raw []byte) []byte {
	headers, message, _ := bytes.Cut(raw, []byte("\n\n"))
	var listed []byte
	for line := range bytes.SplitSeq(headers, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("committer ")) {
			listed = append(append(listed, line...), '\n')
		}
	}
	subject, _, _ := bytes.Cut(bytes.TrimLeft(message, " \t\r\n\v\f"), []byte("\n"))
	return append(append(append(listed, '\n'), subject...), '\n')
}

// ReadView reads the View at the start of WriteView's output, and returns it with its encoded form for DecodeView.
// The commits belong to repo, which may be nil.
func ReadView(repo *Repository, r *bufio.Reader) (*View, []byte, error) {
	encoded, err := readSized(r)
	if err != nil {
		return nil, nil, err
	}
	view, err := DecodeView(repo, encoded)
	return view, encoded, err
}

// rawCommits returns the commits of ids as git stores them.
func (repo *Repository) rawCommits(ctx context.Context, ids []string) (map[string][]byte, error) {
	raws := make(map[string][]byte, len(ids))
	return raws, repo.WithCatFileBatch(ctx, func(batch io.Writer, reader *bufio.Reader) error {
		for _, id := range ids {
			if _, err := batch.Write([]byte(id + "\n")); err != nil {
				return err
			}
			_, typ, size, err := ReadBatchLine(reader)
			if err != nil {
				return err
			}
			raw := make([]byte, size)
			if _, err := io.ReadFull(reader, raw); err != nil {
				return err
			}
			if _, err := reader.Discard(1); err != nil {
				return err
			}
			if typ != "commit" {
				return fmt.Errorf("unexpected type %s of commit %s", typ, id)
			}
			raws[id] = raw
		}
		return nil
	})
}

// decodeCommits returns the commits of rawCommits, which belong to repo (it may be nil).
func decodeCommits(repo *Repository, raws map[string][]byte) (map[string]*Commit, error) {
	commits := make(map[string]*Commit, len(raws))
	for id, raw := range raws {
		objectID, err := NewIDFromString(id)
		if err != nil {
			return nil, err
		}
		if commits[id], err = CommitFromReader(repo, objectID, bytes.NewReader(raw)); err != nil {
			return nil, err
		}
	}
	return commits, nil
}

// writeSized writes v encoded with gob to w, behind the length of that on a line.
func writeSized(w io.Writer, v any) error {
	var encoded bytes.Buffer
	if err := gob.NewEncoder(&encoded).Encode(v); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "%d\n", encoded.Len()); err != nil {
		return err
	}
	_, err := w.Write(encoded.Bytes())
	return err
}

// readSized reads what writeSized wrote, all of it.
func readSized(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	size, err := strconv.ParseUint(strings.TrimSuffix(line, "\n"), 10, 31)
	if err != nil {
		return nil, err
	}
	encoded, err := io.ReadAll(io.LimitReader(r, int64(size)))
	if err != nil {
		return nil, err
	}
	if uint64(len(encoded)) != size {
		return nil, io.ErrUnexpectedEOF
	}
	return encoded, nil
}

// DecodeView returns the View of its encoded form. The commits belong to repo, which may be nil.
func DecodeView(repo *Repository, encoded []byte) (*View, error) {
	view := &View{}
	if err := gob.NewDecoder(bytes.NewReader(encoded)).Decode(view); err != nil {
		return nil, err
	}
	// an answer of a version that didn't know what this one reads of it is one this version can't use
	if view.Kind == ViewFile && view.File == nil {
		return nil, errors.New("the view of a file without the file: written by an older version")
	}
	var err error
	if view.commits, err = decodeCommits(repo, view.Raw); err != nil {
		return nil, err
	}
	view.Raw = nil
	return view, nil
}

// ReadmeExtensions returns the extensions of a README in the order to prefer them, for a reader of language lang
// (such as en-US, or ""):
// 1. Markdown files, with and without localisation, e.g. README.en-us.md or README.md
// 2. Org-Mode files, with and without localisation, e.g. README.en-us.org or README.org
// 3. Txt files, e.g. README.txt
// 4. No extension, e.g. README
func ReadmeExtensions(lang string) []string {
	return append(append(localizedExtensions(".md", lang), localizedExtensions(".org", lang)...), ".txt", "")
}

// localizedExtensions prepends the provided language code with and without a
// regional identifier to the provided extension.
// Note: the language code will always be lower-cased, if a region is present it must be separated with a `-`
// Note: ext should be prefixed with a `.`
func localizedExtensions(ext, languageCode string) (localizedExts []string) {
	if len(languageCode) < 1 {
		return []string{ext}
	}

	lowerLangCode := "." + strings.ToLower(languageCode)

	if strings.Contains(lowerLangCode, "-") {
		underscoreLangCode := strings.ReplaceAll(lowerLangCode, "-", "_")
		indexOfDash := strings.Index(lowerLangCode, "-")
		// e.g. [.zh-cn.md, .zh_cn.md, .zh.md, _zh.md, .md]
		return []string{lowerLangCode + ext, underscoreLangCode + ext, lowerLangCode[:indexOfDash] + ext, "_" + lowerLangCode[1:indexOfDash] + ext, ext}
	}

	// e.g. [.en.md, .md]
	return []string{lowerLangCode + ext, ext}
}

// readme is an entry that can be the README of a tree, by its name.
type readme struct {
	*TreeEntry
	dir    string     // the well-known folder it is in, "" for the tree itself
	target *TreeEntry // the file: the entry or what the symbolic link leads to, nil for a link that leads to no file
}

func (r *ViewReadme) readmeName() (dir, name string, usable bool) { return r.Dir, r.Name, !r.Broken }

// findReadmes returns the entries of a tree that can be its README whatever the reader's language, in the order of
// entries. With tryWellKnownDirs, for the root of a repository, those of docs/, .forgejo/ or .gitea/, and .github/
// follow, in this order.
func findReadmes(entries Entries, tryWellKnownDirs, root bool) ([]*readme, error) {
	var readmes []*readme
	docsEntries := make([]*TreeEntry, 3) // (one of docs/, .gitea/ or .github/)
	for _, entry := range entries {
		if tryWellKnownDirs && entry.IsDir() {
			// as a special case for the top-level repo introduction README,
			// fall back to subfolders, looking for e.g. docs/README.md, .gitea/README.zh-CN.txt, .github/README.txt, ...
			// (note that docsEntries is ignored unless we are at the root)
			lowerName := strings.ToLower(entry.Name())
			switch lowerName {
			case "docs":
				if entry.Name() == "docs" || docsEntries[0] == nil {
					docsEntries[0] = entry
				}
			case ".forgejo":
				if entry.Name() == ".forgejo" || docsEntries[1] == nil {
					docsEntries[1] = entry
				}
			case ".gitea":
				if entry.Name() == ".gitea" || docsEntries[1] == nil {
					docsEntries[1] = entry
				}
			case ".github":
				if entry.Name() == ".github" || docsEntries[2] == nil {
					docsEntries[2] = entry
				}
			}
			continue
		}
		if !strings.HasPrefix(strings.ToLower(entry.Name()), "readme") {
			continue
		}
		r := &readme{TreeEntry: entry, target: entry}
		if entry.IsLink() {
			target, err := entry.FollowLinks()
			if err != nil && !IsErrBadLink(err) {
				return nil, err
			}
			if target != nil && !target.IsExecutable() && !target.IsRegular() {
				target = nil
			}
			r.target = target
		}
		readmes = append(readmes, r)
	}
	if !root {
		return readmes, nil
	}
	own := slices.ContainsFunc(readmes, func(r *readme) bool { return r.target != nil })
	for _, subTreeEntry := range docsEntries {
		if subTreeEntry == nil {
			continue
		}
		subTree := subTreeEntry.Tree()
		if subTree == nil {
			// this should be impossible; if subTreeEntry exists so should this.
			continue
		}
		childEntries, err := subTree.ListEntries()
		var children []*readme
		if err == nil {
			children, err = findReadmes(childEntries, false, false)
		}
		if err != nil {
			if own {
				continue // the tree has a README of its own: a broken folder doesn't take it away
			}
			return nil, err
		}
		for _, child := range children {
			child.dir = subTreeEntry.Name()
		}
		readmes = append(readmes, children...)
	}
	return readmes, nil
}

// pickReadme returns the README among what findReadmes found, with the extensions exts in the order to prefer them:
// of the first folder that has one, the one with the first of exts, and of several of these the last by name.
func pickReadme[T interface {
	readmeName() (dir, name string, usable bool)
}](readmes []T, exts []string) (picked T) {
	files := make([]*T, len(exts)+1)
	names := make([]string, len(exts)+1)
	first := func() *T {
		for _, f := range files {
			if f != nil {
				return f
			}
		}
		return nil
	}
	current := ""
	for i := range readmes {
		dir, name, usable := readmes[i].readmeName()
		if dir != current {
			if f := first(); f != nil {
				return *f
			}
			clear(files)
			current = dir
		}
		if n, ok := util.IsReadmeFileExtension(name, exts...); ok && usable && (files[n] == nil || util.NaturalSortLess(names[n], name)) {
			files[n], names[n] = &readmes[i], name
		}
	}
	if f := first(); f != nil {
		return *f
	}
	return picked
}
