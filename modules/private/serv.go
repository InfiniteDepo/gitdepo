// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"forgejo.org/models/perm"
	"forgejo.org/modules/json"
	"forgejo.org/modules/timeutil"
)

// KeyAndOwner is the response from ServNoCommand: K is asymkey_model.PublicKey and U user_model.User. They are type
// parameters so that this package doesn't import the models, which the lean hook binary (cmd/gitdepo-hook) can't link.
type KeyAndOwner[K, U any] struct {
	Key   *K `json:"key"`
	Owner *U `json:"user"`
}

// ServNoCommand returns information about the provided key
func ServNoCommand[K, U any](ctx context.Context, keyID int64) (*K, *U, error) {
	reqURL := fmt.Sprintf("/api/internal/serv/none/%d", keyID)
	req := newInternalRequest(ctx, reqURL, "GET")
	keyAndOwner, extra := requestJSONResp(req, &KeyAndOwner[K, U]{})
	if extra.HasError() {
		return nil, nil, extra.Error
	}
	return keyAndOwner.Key, keyAndOwner.Owner, nil
}

// ServCommandResults are the results of a call to the private route serv
type ServCommandResults struct {
	IsWiki          bool
	DeployKeyKeyID  int64  // public key ID if the key is a deploy key
	KeyID           int64  // public key
	KeyName         string // this field is ambiguous, it can be the name of DeployKey, or the name of the PublicKey
	UserName        string
	UserEmail       string
	UserID          int64
	OwnerName       string
	GroupName       string // the project of a repository in one, from the database
	RepoName        string
	RepoID          int64
	StorageShare    string             // where the repository's git data is, from the database (repo_model.Repository)
	StorageFolder   string             // "" = at its names under the repository root
	ExpiresUnix     timeutil.TimeStamp // expiry of the key (deploy key or public key) used, 0 = never
	AuditCredential string             // "type:id" of the credential, for the LFS token's cred claim
	RequestID       string             // of the audit entries of this command, passed on to the hooks
}

// ServCommand preps for a serv call
// repoName is `repo` or, for a repository in a project, `project/repo`.
// clientIP is the SSH client address, for the IP allowlist.
func ServCommand(ctx context.Context, keyID int64, ownerName, repoName string, mode perm.AccessMode, clientIP string, verbs ...string) (*ServCommandResults, ResponseExtra) {
	return servCommand(ctx, keyID, ownerName, repoName, mode, clientIP, false, verbs)
}

// ServBitbucketCommand is ServCommand for a Bitbucket path key/slug, which the server maps to the repository imported
// from it.
func ServBitbucketCommand(ctx context.Context, keyID int64, key, slug string, mode perm.AccessMode, clientIP string, verbs ...string) (*ServCommandResults, ResponseExtra) {
	return servCommand(ctx, keyID, key, slug, mode, clientIP, true, verbs)
}

func servCommand(ctx context.Context, keyID int64, ownerName, repoName string, mode perm.AccessMode, clientIP string, bitbucket bool, verbs []string) (*ServCommandResults, ResponseExtra) {
	var reqURL strings.Builder
	group, repoName, _ := strings.Cut(repoName, "/")
	if repoName == "" {
		group, repoName = "", group
	} else {
		group = url.PathEscape(group) + "/"
	}
	fmt.Fprintf(&reqURL, "/api/internal/serv/command/%d/%s/%s%s?mode=%d&ip=%s",
		keyID,
		url.PathEscape(ownerName),
		group,
		url.PathEscape(repoName),
		mode,
		url.QueryEscape(clientIP))
	for _, verb := range verbs {
		if verb != "" {
			fmt.Fprintf(&reqURL, "&verb=%s", url.QueryEscape(verb))
		}
	}
	if bitbucket {
		reqURL.WriteString("&bitbucket=true")
	}
	req := newInternalRequest(ctx, reqURL.String(), "GET")
	return requestJSONResp(req, &ServCommandResults{})
}

// ServOperationSlot waits until the server gives this process one of its git operation slots, and holds it until
// release is called (or the process exits). holder names who asks (see git.AcquireOperation). A busy server answers
// with status 503 and a message for the user.
func ServOperationSlot(ctx context.Context, holder string) (release func(), extra ResponseExtra) {
	ctx, cancel := context.WithCancel(ctx)
	req := newInternalRequest(ctx, "/api/internal/serv/slot?holder="+url.QueryEscape(holder), "GET").SetTimeout(10*time.Second, 0)
	resp, err := req.Response()
	if err != nil {
		cancel()
		extra.UserMsg = "Internal Server Connection Error"
		extra.Error = fmt.Errorf("unable to contact gitea %q: %w", req.GoString(), err)
		return nil, extra
	}
	if resp.StatusCode != http.StatusOK {
		defer cancel()
		defer resp.Body.Close()
		var respErr Response
		_ = json.NewDecoder(resp.Body).Decode(&respErr)
		extra.StatusCode = resp.StatusCode
		extra.UserMsg = respErr.UserMsg
		if extra.UserMsg == "" {
			extra.UserMsg = "Internal Server Error (no message for end users)"
		}
		extra.Error = responseError{statusCode: resp.StatusCode, errorString: respErr.Err}
		return nil, extra
	}
	// the server keeps the slot until this connection closes
	return func() {
		resp.Body.Close()
		cancel()
	}, extra
}

// WriteLockLocation is where the repository's git data is while a ServWriteLock is held.
type WriteLockLocation struct {
	StorageShare  string `json:"storage_share"`
	StorageFolder string `json:"storage_folder"`
}

// ServWriteLock holds the repository's write lock (repo_module.LockWrite) for a push over SSH until release is called,
// and returns the repository's location then: a storage switch waits for the push, and the push goes to where the
// repository is once it may. A push that waited too long is refused with status 503 and a message for the user.
// lost is closed when the server ends the hold early (the lock was lost, or the server is going down): the push must
// stop then.
func ServWriteLock(ctx context.Context, repoID int64) (loc *WriteLockLocation, lost <-chan struct{}, release func(), extra ResponseExtra) {
	ctx, cancel := context.WithCancel(ctx)
	req := newInternalRequest(ctx, fmt.Sprintf("/api/internal/serv/write/%d", repoID), "GET").SetTimeout(10*time.Second, 0)
	resp, err := req.Response()
	if err != nil {
		cancel()
		extra.UserMsg = "Internal Server Connection Error"
		extra.Error = fmt.Errorf("unable to contact gitea %q: %w", req.GoString(), err)
		return nil, nil, nil, extra
	}
	release = func() {
		resp.Body.Close()
		cancel()
	}
	if resp.StatusCode != http.StatusOK {
		defer release()
		var respErr Response
		_ = json.NewDecoder(resp.Body).Decode(&respErr)
		extra.StatusCode = resp.StatusCode
		extra.UserMsg = respErr.UserMsg
		if extra.UserMsg == "" {
			extra.UserMsg = "Internal Server Error (no message for end users)"
		}
		extra.Error = responseError{statusCode: resp.StatusCode, errorString: respErr.Err}
		return nil, nil, nil, extra
	}
	// the server keeps the lock until this connection closes
	loc = &WriteLockLocation{}
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(loc); err != nil {
		release()
		extra.UserMsg = "Internal Server Error (no message for end users)"
		extra.Error = fmt.Errorf("decode the repository location: %w", err)
		return nil, nil, nil, extra
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, resp.Body) // returns when the server ends the hold, or on release
	}()
	return loc, done, release, extra
}
