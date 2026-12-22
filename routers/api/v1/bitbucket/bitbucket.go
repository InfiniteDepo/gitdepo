// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"

	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/services/context"
)

// Version is the Bitbucket Data Center release whose REST API the subset follows (10.2, the long-term support
// release, at its latest bug-fix release).
const (
	Version     = "10.2.11"
	buildNumber = "10002011"
	buildDate   = "1796515200000" // 2026-12-06
)

const (
	defaultLimit = 25
	maxLimit     = 1000
)

// Page is Bitbucket's paged response.
type Page[T any] struct {
	Size          int  `json:"size"`
	Limit         int  `json:"limit"`
	IsLastPage    bool `json:"isLastPage"`
	Values        []T  `json:"values"`
	Start         int  `json:"start"`
	NextPageStart *int `json:"nextPageStart,omitempty"`
}

// pageParams reads `start` and `limit`: start from 0, limit 25 by default and at most 1000. Callers fetch limit+1
// items so newPage can tell whether this is the last page without counting.
func pageParams(ctx *context.APIContext) (start, limit int) {
	return pageParamsWith(ctx, defaultLimit, maxLimit)
}

// maxStart caps `start`, so start+limit+1 fits in 32 bits (git's --count is an int).
const maxStart = math.MaxInt32 - maxChildren - 1

// pageParamsWith is pageParams with another default and cap.
func pageParamsWith(ctx *context.APIContext, def, maximum int) (start, limit int) {
	start = min(max(ctx.FormInt("start"), 0), maxStart)
	limit = ctx.FormInt("limit")
	if limit <= 0 {
		limit = def
	}
	return start, min(limit, maximum)
}

// newPage builds the page from up to limit+1 values.
func newPage[T any](values []T, start, limit int) Page[T] {
	p := Page[T]{Limit: limit, Start: start, IsLastPage: len(values) <= limit, Values: values}
	if !p.IsLastPage {
		p.Values = values[:limit]
		next := start + limit
		p.NextPageStart = &next
	}
	if p.Values == nil {
		p.Values = []T{}
	}
	p.Size = len(p.Values)
	return p
}

// writeNotFound answers 404 in Bitbucket's error shape, with its own exception and message.
func writeNotFound(ctx *context.APIContext, exceptionName, message string) {
	getState(ctx.Req.Context()).shaped = true
	ctx.JSON(http.StatusNotFound, newErrors(exceptionName, message))
}

// readJSON reads a request body of at most 64 KiB; on false it has answered 400.
func readJSON(ctx *context.APIContext, v any) bool {
	if err := json.NewDecoder(io.LimitReader(ctx.Req.Body, 64<<10)).Decode(v); err != nil {
		ctx.Error(http.StatusBadRequest, "", "The request body is not valid JSON for this endpoint.")
		return false
	}
	return true
}

// readOptionalJSON reads a request body that may be left out. A body of any other type than JSON answers 415 rather
// than being skipped, so a field in it (a version) is never ignored; on false it has answered.
func readOptionalJSON(ctx *context.APIContext, v any) bool {
	if ctx.Req.ContentLength == 0 || ctx.Req.Body == nil || ctx.Req.Body == http.NoBody {
		return true
	}
	if t := ctx.Req.Header.Get("Content-Type"); t != "" && !strings.HasPrefix(t, "application/json") {
		ctx.Error(http.StatusUnsupportedMediaType, "", "The request body must be JSON (application/json).")
		return false
	}
	data, err := io.ReadAll(io.LimitReader(ctx.Req.Body, 64<<10+1))
	if err == nil && len(data) == 0 {
		return true
	}
	if err != nil || len(data) > 64<<10 || json.Unmarshal(data, v) != nil {
		ctx.Error(http.StatusBadRequest, "", "The request body is not valid JSON for this endpoint.")
		return false
	}
	return true
}

func serverError(ctx *context.APIContext, title string, err error) {
	ctx.Error(http.StatusInternalServerError, title, err)
}

// ApplicationProperties answers the version Bitbucket clients check before anything else.
func ApplicationProperties(ctx *context.APIContext) {
	ctx.JSON(http.StatusOK, map[string]string{
		"version":     Version,
		"buildNumber": buildNumber,
		"buildDate":   buildDate,
		"displayName": "gitdepo",
	})
}

// NotSupported answers every path under /rest that the subset doesn't serve.
func NotSupported(ctx *context.APIContext) {
	writeNotFound(ctx, exNoSuchEntity,
		"This Bitbucket REST endpoint is not supported by gitdepo. Use the gitdepo API instead: "+setting.AppURL+"api/swagger")
}

// Link is Bitbucket's link.
type Link struct {
	Href string `json:"href"`
	Name string `json:"name,omitempty"`
}

// Project is Bitbucket's RestProject.
type Project struct {
	Key         string            `json:"key"`
	ID          int64             `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Public      bool              `json:"public"`
	Type        string            `json:"type"`
	Links       map[string][]Link `json:"links"`
}

// projectKey is the Bitbucket key of a gitdepo project: the key it was imported with, or ORG~PROJECT.
func projectKey(keys map[int64]string, ownerName string, group *repo_model.RepoGroup) string {
	if key, ok := keys[group.ID]; ok {
		return key
	}
	return strings.ToUpper(ownerName + "~" + group.Name)
}

func toProject(key, ownerName string, group *repo_model.RepoGroup) *Project {
	return &Project{
		Key:         key,
		ID:          group.ID,
		Name:        group.Name,
		Description: group.Description,
		// gitdepo has no anonymous access for a whole project: each repository decides
		Public: false,
		Type:   "NORMAL",
		Links:  map[string][]Link{"self": {{Href: setting.AppURL + url.PathEscape(ownerName) + "/" + url.PathEscape(group.Name)}}},
	}
}

// resolveProject finds the gitdepo project of a Bitbucket project key: the project imported with that key, else
// ORG~PROJECT. It doesn't check that the request may see it.
func resolveProject(ctx *context.APIContext, key string) (*user_model.User, *repo_model.RepoGroup, error) {
	notFound := repo_model.ErrRepoGroupNotExist
	ownerID, groupID, ok, err := repo_model.GetRepoGroupIDByBitbucketKey(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	var org *user_model.User
	if ok {
		org, err = user_model.GetUserByID(ctx, ownerID)
	} else if orgName, groupName, found := strings.Cut(key, "~"); found && orgName != "" && groupName != "" {
		org, err = user_model.GetUserByName(ctx, orgName)
	} else {
		return nil, nil, notFound
	}
	if user_model.IsErrUserNotExist(err) {
		return nil, nil, notFound
	} else if err != nil {
		return nil, nil, err
	}
	if !org.IsOrganization() {
		return nil, nil, notFound
	}
	var group *repo_model.RepoGroup
	if ok {
		group, err = repo_model.GetRepoGroupByID(ctx, org.ID, groupID)
	} else {
		_, groupName, _ := strings.Cut(key, "~")
		group, err = repo_model.GetRepoGroupByName(ctx, org.ID, groupName)
	}
	if err != nil {
		return nil, nil, err
	}
	return org, group, nil
}

func projectMissing(key string) string {
	return fmt.Sprintf("Project %s does not exist.", key)
}

func isNotFound(err error) bool {
	return errors.Is(err, repo_model.ErrRepoGroupNotExist) || repo_model.IsErrRepoNotExist(err) || user_model.IsErrUserNotExist(err)
}
