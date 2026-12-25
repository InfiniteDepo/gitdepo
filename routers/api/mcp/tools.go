// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"bytes"
	stdctx "context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	repoScope      = auth_model.GetRequiredScopes(auth_model.Read, auth_model.AccessTokenScopeCategoryRepository)
	orgScope       = auth_model.GetRequiredScopes(auth_model.Read, auth_model.AccessTokenScopeCategoryOrganization)
	orgRepoScope   = auth_model.GetRequiredScopes(auth_model.Read, auth_model.AccessTokenScopeCategoryRepository, auth_model.AccessTokenScopeCategoryOrganization)
	issueScope     = auth_model.GetRequiredScopes(auth_model.Read, auth_model.AccessTokenScopeCategoryRepository, auth_model.AccessTokenScopeCategoryIssue)
	repoWriteScope = auth_model.GetRequiredScopes(auth_model.Write, auth_model.AccessTokenScopeCategoryRepository)
	// a comment is written through the issue routes, after reading the pull request through the repository routes
	issueWriteScope = append(auth_model.GetRequiredScopes(auth_model.Read, auth_model.AccessTokenScopeCategoryRepository),
		auth_model.GetRequiredScopes(auth_model.Write, auth_model.AccessTokenScopeCategoryIssue)...)
	closedWorld = false
)

// call is one tool call: what it names, for the audit log.
type call struct {
	*caller
	repo, org string
}

// add registers a read-only tool, only if the token has every scope it needs: discovery shows what a call may use,
// and the API checks the call again.
func add[In any](s *mcp.Server, c *caller, name, desc string, scopes []auth_model.AccessTokenScope, run func(*call, In) (any, error)) {
	register(s, c, &mcp.Tool{
		Name:        name,
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closedWorld},
	}, scopes, run)
}

// addWrite registers a write tool, only if the token has every scope it needs.
func addWrite[In any](s *mcp.Server, c *caller, name, desc string, destructive bool, scopes []auth_model.AccessTokenScope, run func(*call, In) (any, error)) {
	register(s, c, &mcp.Tool{
		Name:        name,
		Description: desc,
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &destructive, OpenWorldHint: &closedWorld},
	}, scopes, run)
}

func register[In any](s *mcp.Server, c *caller, tool *mcp.Tool, scopes []auth_model.AccessTokenScope, run func(*call, In) (any, error)) {
	if !c.allows(scopes) {
		return
	}
	name := tool.Name
	if c.registered == nil {
		c.registered = map[string]bool{}
	}
	c.registered[name] = true
	mcp.AddTool(s, tool, func(ctx stdctx.Context, _ *mcp.CallToolRequest, in In) (_ *mcp.CallToolResult, out any, err error) {
		k := &call{caller: c}
		if r, ok := ctx.Value(recordedKey{}).(*bool); ok {
			*r = true
		}
		defer func() {
			// the SDK calls tools on goroutines of its own, where a panic would end the process
			if r := recover(); r != nil {
				log.Error("MCP tool %s panicked: %v\n%s", name, r, log.Stack(2))
				out, err = nil, &apiError{status: http.StatusInternalServerError}
			}
			c.record(name, k.repo, k.org, err)
		}()
		out, err = run(k, in)
		return nil, out, err
	})
}

type recordedKey struct{}

// recordRefused records the tools/call requests the SDK answers without running a tool (an unknown tool or one the
// token's scopes hide, arguments that don't match its schema) as failed calls, like the ones a tool refuses.
func (c *caller) recordRefused(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx stdctx.Context, method string, req mcp.Request) (mcp.Result, error) {
		call, ok := req.(*mcp.CallToolRequest)
		if method != "tools/call" || !ok {
			return next(ctx, method, req)
		}
		recorded := false
		res, err := next(stdctx.WithValue(ctx, recordedKey{}, &recorded), method, req)
		if !recorded {
			name := ""
			if call.Params != nil {
				name = util.StripControl(call.Params.Name)
			}
			name, _ = util.SplitStringAtByteN(name, 64)
			status := http.StatusUnprocessableEntity
			if !c.registered[name] {
				status = http.StatusNotFound
			}
			c.record(name, "", "", &apiError{status: status})
		}
		return res, err
	}
}

// repoPath names the repository of the call and returns its API path followed by rest.
func (k *call) repoPath(r repoRef, rest ...string) (string, error) {
	k.repo = r.Repo
	return r.path(rest...)
}

func (k *call) repoObject(r repoRef, rest string, q url.Values) (rawJSON, error) {
	p, err := k.repoPath(r, rest)
	if err != nil {
		return nil, err
	}
	return k.object(p, q)
}

// repoSend sends a write to a fixed route of the repository.
func (k *call) repoSend(method string, r repoRef, rest string, body any) (rawJSON, error) {
	p, err := k.repoPath(r, rest)
	if err != nil {
		return nil, err
	}
	return k.send(method, p, body, maxResponse)
}

func (k *call) repoList(r repoRef, rest string, q url.Values, pg page) (any, error) {
	p, err := k.repoPath(r, rest)
	if err != nil {
		return nil, err
	}
	return k.list(p, q, pg)
}

type (
	orgPage struct {
		Org string `json:"org" jsonschema:"the organization"`
		page
	}
	reposSearchIn struct {
		Query string `json:"query,omitempty" jsonschema:"text to search in repository names"`
		page
	}
	reposIn struct {
		reposSearchIn
		Org       string `json:"org,omitempty" jsonschema:"only repositories of this organization"`
		ProjectID int64  `json:"project_id,omitempty" jsonschema:"only repositories of this project of org (from git_projects_list)"`
	}
	repoPage struct {
		repoRef
		page
	}
	commitsIn struct {
		repoRef
		Ref  string `json:"ref,omitempty" jsonschema:"branch, tag or commit to list from (default: the default branch)"`
		Path string `json:"path,omitempty" jsonschema:"only commits that change this path"`
		page
	}
	shaIn struct {
		repoRef
		SHA string `json:"sha" jsonschema:"commit SHA, branch or tag"`
	}
	pathIn struct {
		repoRef
		Ref  string `json:"ref,omitempty" jsonschema:"branch, tag or commit (default: the default branch)"`
		Path string `json:"path,omitempty" jsonschema:"path in the repository (default: the root)"`
	}
	fileIn struct {
		repoRef
		Ref  string `json:"ref,omitempty" jsonschema:"branch, tag or commit (default: the default branch)"`
		Path string `json:"path" jsonschema:"file path in the repository"`
	}
	compareIn struct {
		repoRef
		Base string `json:"base" jsonschema:"base branch, tag or commit"`
		Head string `json:"head" jsonschema:"head branch, tag or commit"`
	}
	searchIn struct {
		Repo   string `json:"repo,omitempty" jsonschema:"the repository: owner/repo or owner/project/repo (default: every repository the token can read)"`
		Query  string `json:"query" jsonschema:"the query, at most 256 characters: a term, or for an index search the query language of the tool description"`
		Branch string `json:"branch,omitempty" jsonschema:"an indexed branch, or all (default: the default branch); needs repo"`
		Ref    string `json:"ref,omitempty" jsonschema:"a branch, tag or commit to search exactly with git grep, indexed or not; needs repo, not with branch"`
		Mode   string `json:"mode,omitempty" jsonschema:"exact (default), union, fuzzy or regex (POSIX extended with ref)"`
		page
	}
	prListIn struct {
		repoRef
		State string `json:"state,omitempty" jsonschema:"open (default), closed or all"`
		page
	}
	prIn struct {
		repoRef
		Number int64 `json:"number" jsonschema:"the pull request number"`
	}
	prPage struct {
		prIn
		page
	}
	refIn struct {
		repoRef
		Ref string `json:"ref" jsonschema:"branch, tag or commit SHA"`
	}
)

func (p prIn) pull(rest string) string {
	return "/pulls/" + strconv.FormatInt(p.Number, 10) + rest
}

// newServer builds the tools the caller's token may use.
func newServer(c *caller) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "gitdepo", Version: setting.AppVer}, &mcp.ServerOptions{SchemaCache: schemas})
	s.AddReceivingMiddleware(c.recordRefused)

	add(s, c, "git_projects_list", "List the projects of an organization.", orgScope, func(k *call, in orgPage) (any, error) {
		k.org = in.Org
		return k.list("/orgs/"+url.PathEscape(in.Org)+"/projects", nil, in.page)
	})
	searchRepos := func(k *call, in reposSearchIn) (any, error) {
		return k.list("/repos/search", url.Values{"q": {in.Query}}, in.page)
	}
	if c.allows(orgRepoScope) {
		add(s, c, "git_repos_list", "List or search the repositories you can read, optionally of one organization or project.", repoScope, func(k *call, in reposIn) (any, error) {
			switch {
			case in.ProjectID != 0:
				if in.Org == "" {
					return nil, errors.New("project_id needs org")
				}
				k.org = in.Org
				return k.list("/orgs/"+url.PathEscape(in.Org)+"/projects/"+strconv.FormatInt(in.ProjectID, 10)+"/repos", nil, in.page)
			case in.Org != "":
				k.org = in.Org
				return k.list("/orgs/"+url.PathEscape(in.Org)+"/repos", nil, in.page)
			}
			return searchRepos(k, in.reposSearchIn)
		})
	} else {
		// without the organization scope the organization and project filters would only be refused
		add(s, c, "git_repos_list", "List or search the repositories you can read.", repoScope, searchRepos)
	}
	add(s, c, "git_repo_get", "Get a repository.", repoScope, func(k *call, in repoRef) (any, error) {
		return k.repoObject(in, "", nil)
	})
	add(s, c, "git_branches_list", "List the branches of a repository.", repoScope, func(k *call, in repoPage) (any, error) {
		return k.repoList(in.repoRef, "/branches", nil, in.page)
	})
	add(s, c, "git_tags_list", "List the tags of a repository.", repoScope, func(k *call, in repoPage) (any, error) {
		return k.repoList(in.repoRef, "/tags", nil, in.page)
	})
	add(s, c, "git_commits_list", "List commits, newest first, from a ref and optionally only those changing a path.", repoScope, func(k *call, in commitsIn) (any, error) {
		q := url.Values{"stat": {"false"}, "verification": {"false"}, "files": {"false"}}
		if in.Ref != "" {
			q.Set("sha", in.Ref)
		}
		if in.Path != "" {
			q.Set("path", in.Path)
		}
		return k.repoList(in.repoRef, "/commits", q, in.page)
	})
	add(s, c, "git_commit_get", "Get a commit with the files it changes.", repoScope, func(k *call, in shaIn) (any, error) {
		return k.repoObject(in.repoRef, "/git/commits/"+url.PathEscape(in.SHA), url.Values{"verification": {"false"}})
	})
	add(s, c, "git_tree_list", "List a directory of a repository at a ref.", repoScope, func(k *call, in pathIn) (any, error) {
		rest := "/contents"
		if p := strings.Trim(in.Path, "/"); p != "" {
			rest += "/" + escapePath(p)
		}
		body, err := k.repoObject(in.repoRef, rest, refQuery(in.Ref))
		if err != nil {
			return nil, err
		}
		var entries []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Type string `json:"type"`
			Size int64  `json:"size"`
			SHA  string `json:"sha"`
		}
		if json.Unmarshal(body, &entries) != nil {
			return nil, errors.New("not a directory: use git_file_read")
		}
		return map[string]any{"items": entries}, nil
	})
	add(s, c, "git_file_read", "Read a text file of a repository at a ref, up to 1 MiB.", repoScope, func(k *call, in fileIn) (any, error) {
		p := strings.Trim(in.Path, "/")
		if p == "" {
			return nil, errors.New("path is required")
		}
		rp, err := k.repoPath(in.repoRef, "/raw/"+escapePath(p))
		if err != nil {
			return nil, err
		}
		w, err := k.get(rp, refQuery(in.Ref), maxText) // the API stops writing beyond 1 MiB
		if err != nil {
			return nil, err
		}
		if w.over {
			return nil, errors.New("the file is larger than 1 MiB")
		}
		text := w.body.Bytes()
		if !utf8.Valid(text) || bytes.IndexByte(text, 0) >= 0 {
			return nil, errors.New("the file is not UTF-8 text")
		}
		return map[string]any{"path": p, "size": len(text), "text": string(text)}, nil
	})
	add(s, c, "git_compare", "Compare two refs: the commits of head not in base and the changed files.", repoScope, func(k *call, in compareIn) (any, error) {
		if in.Base == "" || in.Head == "" {
			return nil, errors.New("base and head are required")
		}
		return k.repoObject(in.repoRef, "/compare/"+escapePath(in.Base)+"..."+escapePath(in.Head), nil)
	})
	add(s, c, "code_search", "Search code: the index of every repository the token can read, the index of one repository, or one repository at any branch, tag or commit (incomplete is true when a limit cut that search short). An index search takes words, \"quoted text\", /regex/, AND, OR, NOT, parentheses and the filters repo:, -repo:, file:, -file:, lang:, case:yes, branch: and type:file; ignored lists the parts the code indexer left out.", repoScope, func(k *call, in searchIn) (any, error) {
		q := url.Values{"q": {in.Query}}
		for key, v := range map[string]string{"branch": in.Branch, "ref": in.Ref, "mode": in.Mode} {
			if v != "" {
				q.Set(key, v)
			}
		}
		if in.Repo == "" {
			if in.Branch != "" || in.Ref != "" {
				return nil, errors.New("branch and ref need repo")
			}
			return k.list("/search/code", q, in.page)
		}
		return k.repoList(repoRef{Repo: in.Repo}, "/search/code", q, in.page)
	})
	add(s, c, "pr_list", "List the pull requests of a repository.", repoScope, func(k *call, in prListIn) (any, error) {
		q := url.Values{}
		if in.State != "" {
			q.Set("state", in.State)
		}
		return k.repoList(in.repoRef, "/pulls", q, in.page)
	})
	add(s, c, "pr_get", "Get a pull request.", repoScope, func(k *call, in prIn) (any, error) {
		return k.repoObject(in.repoRef, in.pull(""), nil)
	})
	add(s, c, "pr_diff", "Get the diff of a pull request, cut after 1 MiB.", repoScope, func(k *call, in prIn) (any, error) {
		p, err := k.repoPath(in.repoRef, in.pull(".diff"))
		if err != nil {
			return nil, err
		}
		w, err := k.get(p, nil, maxText)
		if err != nil {
			return nil, err
		}
		diff := w.body.Bytes()
		if w.over {
			if i := strings.LastIndexByte(string(diff), '\n'); i >= 0 {
				diff = diff[:i+1]
			}
		}
		if !utf8.Valid(diff) {
			diff = []byte(strings.ToValidUTF8(string(diff), "�"))
		}
		return map[string]any{"diff": string(diff), "truncated": w.over}, nil
	})
	add(s, c, "pr_changes", "List the files a pull request changes.", repoScope, func(k *call, in prPage) (any, error) {
		return k.repoList(in.repoRef, in.pull("/files"), nil, in.page)
	})
	add(s, c, "pr_commits", "List the commits of a pull request.", repoScope, func(k *call, in prPage) (any, error) {
		return k.repoList(in.repoRef, in.pull("/commits"), url.Values{"verification": {"false"}, "files": {"false"}}, in.page)
	})
	add(s, c, "pr_activities", "List the timeline of a pull request: comments, reviews, pushes and other events.", issueScope, func(k *call, in prPage) (any, error) {
		if _, err := k.repoObject(in.repoRef, in.pull(""), nil); err != nil { // a pull request, readable as one
			return nil, err
		}
		return k.repoList(in.repoRef, "/issues/"+strconv.FormatInt(in.Number, 10)+"/timeline", nil, in.page)
	})
	add(s, c, "pr_comments_list", "List the comments of a pull request: general comments, and reviews with their inline comments (the first 100 reviews).", issueScope, func(k *call, in prIn) (any, error) {
		if _, err := k.repoObject(in.repoRef, in.pull(""), nil); err != nil { // a pull request, readable as one
			return nil, err
		}
		comments, err := k.repoObject(in.repoRef, "/issues/"+strconv.FormatInt(in.Number, 10)+"/comments", nil)
		if err != nil {
			return nil, err
		}
		body, err := k.repoObject(in.repoRef, in.pull("/reviews"), url.Values{"limit": {strconv.Itoa(maxLimit)}})
		if err != nil {
			return nil, err
		}
		var reviews []map[string]any
		if err := json.Unmarshal(body, &reviews); err != nil {
			return nil, err
		}
		for _, r := range reviews {
			if n, _ := r["comments_count"].(float64); n == 0 {
				continue
			}
			id, _ := r["id"].(float64)
			inline, err := k.repoObject(in.repoRef, in.pull("/reviews/"+strconv.FormatInt(int64(id), 10)+"/comments"), nil)
			if err != nil {
				return nil, err
			}
			r["comments"] = inline
		}
		return map[string]any{"comments": comments, "reviews": reviews}, nil
	})
	add(s, c, "pr_merge_check", "Check whether a pull request can be merged now, and what prevents it.", repoScope, func(k *call, in prIn) (any, error) {
		return k.repoObject(in.repoRef, in.pull("/merge-check"), nil)
	})
	add(s, c, "build_status_list", "List the build statuses of a commit, with their combined state.", repoScope, func(k *call, in refIn) (any, error) {
		if in.Ref == "" {
			return nil, errors.New("ref is required")
		}
		return k.repoObject(in.repoRef, "/commits/"+url.PathEscape(in.Ref)+"/status", nil)
	})
	addWriteTools(s, c)
	return s
}

func refQuery(ref string) url.Values {
	if ref == "" {
		return nil
	}
	return url.Values{"ref": {ref}}
}
