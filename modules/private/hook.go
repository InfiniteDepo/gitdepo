// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/git/pushoptions"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
)

// Git environment variables
const (
	GitAlternativeObjectDirectories = "GIT_ALTERNATE_OBJECT_DIRECTORIES"
	GitObjectDirectory              = "GIT_OBJECT_DIRECTORY"
	GitQuarantinePath               = "GIT_QUARANTINE_PATH"
)

// HookOptions represents the options for the Hook calls
type HookOptions struct {
	OldCommitIDs                    []string
	NewCommitIDs                    []string
	RefFullNames                    []git.RefName
	UserID                          int64
	UserName                        string
	GitObjectDirectory              string
	GitAlternativeObjectDirectories string
	GitQuarantinePath               string
	GitPushOptions                  map[string]string
	PullRequestID                   int64
	MergeForwardPRID                int64 // the merged pull request whose merge forward step this push is
	PushTrigger                     PushTrigger
	DeployKeyKeyID                  int64 // public key ID if the pusher is a deploy key; UserID is then the repo's owner.
	IsWiki                          bool
	ActionTaskID                    int64 // the Actions task whose token pushes (UserID is the Actions user)
	// who pushes, for the audit log: set by the server (serv, git HTTP, web pushes) and checked again by the hook
	AuditCredential, AuditIP, AuditRequestID string
	AuditSudoByID                            int64 // the admin who pushes with API sudo (0: none)
	// SendsFacts: the hook answers a request for facts about the pushed commits (HookPreReceiveResult.NeedFacts)
	SendsFacts bool           `json:",omitempty"`
	FactsDir   string         `json:"-"` // the repository with the pushed commits; empty: the working directory, where git runs hooks
	Facts      []PushFactData `json:",omitempty"`
}

func (o *HookOptions) GetGitPushOptions() pushoptions.Interface {
	return pushoptions.NewFromMap(&o.GitPushOptions)
}

// SSHLogOption ssh log options
type SSHLogOption struct {
	Level   log.Level
	Message string
}

// HookPostReceiveResult represents an individual result from PostReceive
type HookPostReceiveResult struct {
	Results      []HookPostReceiveBranchResult
	RepoWasEmpty bool
	Err          string
	// Notice is shown in git's output after the push (a storage move of the repository runs)
	Notice string `json:",omitempty"`
}

// HookPostReceiveBranchResult represents an individual branch result from PostReceive
type HookPostReceiveBranchResult struct {
	Message   bool
	Create    bool
	Branch    string
	CreateURL string
	PullURLS  []string
}

// HookProcReceiveResult represents an individual result from ProcReceive
type HookProcReceiveResult struct {
	Results []HookProcReceiveRefResult
	Err     string
}

// HookProcReceiveRefResult represents an individual result from ProcReceive
type HookProcReceiveRefResult struct {
	OldOID       string
	NewOID       string
	Ref          string
	OriginalRef  git.RefName
	IsForcePush  bool
	IsNotMatched bool
	Err          string
}

// PushFactData is the answer to one git.PushFact.
type PushFactData struct {
	git.PushFact
	Data     []byte
	TooLarge bool `json:",omitempty"` // the answer doesn't fit in MaxPushFactData, Data is empty
}

// MaxPushFactData is how much one call sends of all facts together, so a huge push can't fill the memory of the hook
// or of the main instance.
const MaxPushFactData = 32 << 20

// HookPreReceiveResult is what the main instance answers a hook with SendsFacts before it has decided: the facts it
// needs to decide. A decision is a plain 200 (allowed) or an error.
type HookPreReceiveResult struct {
	NeedFacts []git.PushFact
}

func hookPreReceive(ctx context.Context, repoID int64, opts HookOptions) (*ResponseText, ResponseExtra) {
	reqURL := fmt.Sprintf("/api/internal/hook/pre-receive/%d", repoID)
	req := newInternalRequest(ctx, reqURL, "POST", opts)
	req.SetReadWriteTimeout(time.Duration(60+len(opts.OldCommitIDs)) * time.Second)
	return requestJSONResp(req, &ResponseText{})
}

// HookPreReceive checks whether the provided commits are allowed. With opts.SendsFacts, the main instance may ask for
// facts about them: they are read in opts.FactsDir and sent with a second call. Anything but a plain "ok" to the last
// call refuses the push.
func HookPreReceive(ctx context.Context, repoID int64, opts HookOptions) ResponseExtra {
	refused := func(err error) ResponseExtra {
		return ResponseExtra{UserMsg: "Internal Server Error (unable to check the push)", Error: err}
	}
	text, extra := hookPreReceive(ctx, repoID, opts)
	if extra.HasError() || text.Text == "ok" {
		return extra
	}
	var result HookPreReceiveResult
	if err := json.Unmarshal([]byte(text.Text), &result); err != nil || len(result.NeedFacts) == 0 {
		return refused(fmt.Errorf("unexpected pre-receive answer %q: %v", text.Text, err))
	}
	left := MaxPushFactData
	for _, fact := range result.NeedFacts {
		data := PushFactData{PushFact: fact}
		err := fact.Read(ctx, opts.FactsDir, nil, func(r io.Reader) (err error) {
			if data.Data, err = io.ReadAll(io.LimitReader(r, int64(left)+1)); err == nil && len(data.Data) > left {
				return errPushFactTooLarge
			}
			return err
		})
		if errors.Is(err, errPushFactTooLarge) {
			data.Data, data.TooLarge = nil, true
		} else if err != nil {
			return refused(fmt.Errorf("unable to read %s of the push: %w", fact.Kind, err))
		}
		left -= len(data.Data)
		opts.Facts = append(opts.Facts, data)
	}
	if text, extra = hookPreReceive(ctx, repoID, opts); !extra.HasError() && text.Text != "ok" {
		return refused(fmt.Errorf("unexpected pre-receive answer to the facts: %q", text.Text))
	}
	return extra
}

var errPushFactTooLarge = errors.New("push too large")

// EnvBlobPush names, to the reference-transaction hook, a push to a repository in blob storage (modules/gitblob).
const EnvBlobPush = "GITDEPO_BLOB_PUSH"

// HookBlobCommitRoute is where a Git pod takes HookBlobCommit on its own socket.
const HookBlobCommitRoute = "POST /api/internal/git-blob/{push}"

// HookBlobCommit stores the ref updates of a push (lines of "<old> <new> <ref>") and its objects in blob storage.
func HookBlobCommit(ctx context.Context, push string, updates []string) ResponseExtra {
	req := newInternalRequest(ctx, "/api/internal/git-blob/"+url.PathEscape(push), "POST", updates)
	req.SetReadWriteTimeout(time.Hour) // the upload of a large push
	_, extra := requestJSONResp(req, &Response{})
	return extra
}

// HookBlobPrepareRoute is where a Git pod takes HookBlobPrepare on its own socket.
const HookBlobPrepareRoute = "POST /api/internal/git-blob/{push}/prepare"

// HookBlobPrepareOptions are the ref updates of a push (lines of "<old> <new> <ref>") and git's quarantine directory of
// its objects (GIT_QUARANTINE_PATH).
type HookBlobPrepareOptions struct {
	Updates    []string
	Quarantine string
}

// HookBlobPrepare uploads the objects of a push that the main instance accepted to blob storage, before git locks its
// refs; HookBlobCommit then only stores the ref updates.
func HookBlobPrepare(ctx context.Context, push string, opts HookBlobPrepareOptions) ResponseExtra {
	req := newInternalRequest(ctx, "/api/internal/git-blob/"+url.PathEscape(push)+"/prepare", "POST", opts)
	req.SetReadWriteTimeout(time.Hour) // the upload of a large push
	_, extra := requestJSONResp(req, &Response{})
	return extra
}

// HookPostReceive updates services and users
func HookPostReceive(ctx context.Context, repoID int64, opts HookOptions) (*HookPostReceiveResult, ResponseExtra) {
	reqURL := fmt.Sprintf("/api/internal/hook/post-receive/%d", repoID)
	req := newInternalRequest(ctx, reqURL, "POST", opts)
	req.SetReadWriteTimeout(time.Duration(60+len(opts.OldCommitIDs)) * time.Second)
	return requestJSONResp(req, &HookPostReceiveResult{})
}

// HookPushAudit records the push in the audit log once, after post-receive, with all of its refs
func HookPushAudit(ctx context.Context, repoID int64, opts HookOptions) ResponseExtra {
	reqURL := fmt.Sprintf("/api/internal/hook/push-audit/%d", repoID)
	req := newInternalRequest(ctx, reqURL, "POST", opts)
	req.SetReadWriteTimeout(time.Duration(60+len(opts.OldCommitIDs)/30) * time.Second)
	_, extra := requestJSONResp(req, &ResponseText{})
	return extra
}

// HookProcReceive proc-receive hook
func HookProcReceive(ctx context.Context, repoID int64, opts HookOptions) (*HookProcReceiveResult, ResponseExtra) {
	reqURL := fmt.Sprintf("/api/internal/hook/proc-receive/%d", repoID)

	req := newInternalRequest(ctx, reqURL, "POST", opts)
	req.SetReadWriteTimeout(time.Duration(60+len(opts.OldCommitIDs)) * time.Second)
	return requestJSONResp(req, &HookProcReceiveResult{})
}

// SetDefaultBranch will set the default branch to the provided branch for the provided repository
func SetDefaultBranch(ctx context.Context, repoID int64, branch string) ResponseExtra {
	reqURL := fmt.Sprintf("/api/internal/hook/set-default-branch/%d/%s", repoID, url.PathEscape(branch))
	req := newInternalRequest(ctx, reqURL, "POST")
	_, extra := requestJSONResp(req, &ResponseText{})
	return extra
}

// SSHLog sends ssh error log response
func SSHLog(ctx context.Context, level log.Level, msg string) error {
	req := newInternalRequest(ctx, "/api/internal/ssh/log", "POST", &SSHLogOption{Level: level, Message: msg})
	_, extra := requestJSONResp(req, &ResponseText{})
	return extra.Error
}
