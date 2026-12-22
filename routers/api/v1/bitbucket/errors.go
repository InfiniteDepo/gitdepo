// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package bitbucket serves a subset of the Bitbucket Data Center REST API (10.2) under /rest, so scripts, IDE
// plugins and CI integrations written for Bitbucket keep working. Authentication, token scopes and permission checks
// are the native API's; only paths and JSON shapes are Bitbucket's.
package bitbucket

import (
	"bytes"
	"context"
	"net/http"

	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/web/middleware"
)

// Exception names of Bitbucket's error shape.
const (
	exAuthorisation = "com.atlassian.bitbucket.AuthorisationException"
	exNoSuchEntity  = "com.atlassian.bitbucket.NoSuchEntityException"
	exNoSuchProject = "com.atlassian.bitbucket.project.NoSuchProjectException"
	exNoSuchRepo    = "com.atlassian.bitbucket.repository.NoSuchRepositoryException"
	exNoSuchBranch  = "com.atlassian.bitbucket.repository.NoSuchBranchException"
	exNoSuchTag     = "com.atlassian.bitbucket.repository.NoSuchTagException"
	exNoSuchCommit  = "com.atlassian.bitbucket.commit.NoSuchCommitException"
	exNoSuchUser    = "com.atlassian.bitbucket.user.NoSuchUserException"
	exNoSuchGroup   = "com.atlassian.bitbucket.user.NoSuchGroupException"
	exValidation    = "com.atlassian.bitbucket.validation.ArgumentValidationException"
	exRateLimited   = "com.atlassian.bitbucket.throttle.ResourceBusyException"
	exServerError   = "com.atlassian.bitbucket.ServiceException"
)

// ErrorMessage is one entry of Bitbucket's error shape.
type ErrorMessage struct {
	Context       *string `json:"context"`
	Message       string  `json:"message"`
	ExceptionName string  `json:"exceptionName"`
}

// Errors is Bitbucket's error shape.
type Errors struct {
	Errors []ErrorMessage `json:"errors"`
}

func newErrors(exceptionName, message string) Errors {
	return Errors{Errors: []ErrorMessage{{Message: message, ExceptionName: exceptionName}}}
}

type stateKey struct{}

// state is per request: the 404 every miss of the request answers, so a resource the caller can't see answers
// exactly like a missing one, whichever check refused it.
type state struct {
	notFound *Errors
	shaped   bool                      // the handler wrote a body in Bitbucket's shape itself
	group    *repo_model.RepoGroup     // the project of the request (ProjectAssignment) or of its repository (RepoAssignment)
	key      string                    // the Bitbucket key of group, once known
	project  *projectRequest           // a project create request (ProjectCreateAssignment)
	pull     *issues_model.PullRequest // the pull request of the request (PullRequestAssignment)
}

func getState(ctx context.Context) *state {
	if s, ok := ctx.Value(stateKey{}).(*state); ok {
		return s
	}
	return &state{}
}

func setNotFound(ctx context.Context, exceptionName, message string) {
	e := newErrors(exceptionName, message)
	getState(ctx).notFound = &e
}

func notFoundBody(ctx context.Context) Errors {
	if s := getState(ctx); s.notFound != nil {
		return *s.notFound
	}
	return newErrors(exNoSuchEntity, "The requested resource does not exist.")
}

// maxErrorBody caps the error body read back from the native handlers.
const maxErrorBody = 64 << 10

// errorWriter holds back an error response (status 400 and above) so ErrorShape can answer it in Bitbucket's shape.
type errorWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *errorWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	if status < http.StatusBadRequest {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *errorWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.status < http.StatusBadRequest {
		return w.ResponseWriter.Write(b)
	}
	if room := maxErrorBody - w.body.Len(); room > 0 {
		w.body.Write(b[:min(len(b), room)])
	}
	return len(b), nil
}

func (w *errorWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// ErrorShape answers every error of the Bitbucket routes, the native middleware's (authentication, scopes, rate
// limit, permission) included, in Bitbucket's error shape. A body a handler wrote with writeNotFound is kept; any other
// 404 is the request's one not-found answer (setNotFound).
func ErrorShape(next http.Handler) http.Handler {
	return http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
		w := &errorWriter{ResponseWriter: resp}
		req = req.WithContext(context.WithValue(req.Context(), stateKey{}, &state{}))
		func() {
			// a refused form (FormRefused) panics after writing its 400 or 413: answer it here, or the held back
			// response would never be written
			defer func() {
				if p := recover(); p != nil {
					if _, ok := p.(middleware.FormRefused); !ok {
						panic(p)
					}
				}
			}()
			next.ServeHTTP(w, req)
		}()
		if w.status < http.StatusBadRequest {
			return
		}
		body := w.body.Bytes()
		var parsed struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &parsed)
		var out Errors
		switch {
		case getState(req.Context()).shaped:
			resp.WriteHeader(w.status)
			_, _ = resp.Write(body)
			return
		case w.status == http.StatusNotFound:
			out = notFoundBody(req.Context())
		default:
			message := parsed.Message
			if message == "" && len(body) > 0 && body[0] != '{' {
				message = string(bytes.TrimSpace(body))
			}
			if message == "" {
				message = http.StatusText(w.status)
			}
			out = newErrors(exceptionFor(w.status), message)
		}
		data, err := json.Marshal(out)
		if err != nil {
			data = []byte(`{"errors":[]}`)
		}
		h := resp.Header()
		h.Del("Content-Length")
		h.Set("Content-Type", "application/json;charset=UTF-8")
		resp.WriteHeader(w.status)
		_, _ = resp.Write(data)
	})
}

func exceptionFor(status int) string {
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return exAuthorisation
	case status == http.StatusTooManyRequests:
		return exRateLimited
	case status >= http.StatusInternalServerError:
		return exServerError
	default:
		return exValidation
	}
}
