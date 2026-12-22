// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"forgejo.org/models/db"
	webhook_model "forgejo.org/models/webhook"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/validation"
	webhook_module "forgejo.org/modules/webhook"
	"forgejo.org/services/context"
	webhook_service "forgejo.org/services/webhook"
)

const exNoSuchWebhook = "com.atlassian.bitbucket.webhook.NoSuchWebhookException"

// Webhook is Bitbucket's RestWebhook. The secret and the credentials are never answered.
type Webhook struct {
	ID                      int64             `json:"id"`
	Name                    string            `json:"name"`
	CreatedDate             int64             `json:"createdDate"`
	UpdatedDate             int64             `json:"updatedDate"`
	Events                  []string          `json:"events"`
	Configuration           map[string]string `json:"configuration"`
	URL                     string            `json:"url"`
	Active                  bool              `json:"active"`
	ScopeType               string            `json:"scopeType"`
	SslVerificationRequired bool              `json:"sslVerificationRequired"`
}

// webhookEvent maps a Bitbucket event key to the native events that deliver it.
type webhookEvent struct {
	key string
	set func(*webhook_module.HookEvents)
	has func(*webhook_model.Webhook) bool
}

var webhookEvents = []webhookEvent{
	{"repo:refs_changed", func(e *webhook_module.HookEvents) { e.Push, e.Create, e.Delete = true, true, true }, (*webhook_model.Webhook).HasPushEvent},
	{"repo:forked", func(e *webhook_module.HookEvents) { e.Fork = true }, (*webhook_model.Webhook).HasForkEvent},
	{"pr:opened", func(e *webhook_module.HookEvents) { e.PullRequest = true }, (*webhook_model.Webhook).HasPullRequestEvent},
	{"pr:modified", func(e *webhook_module.HookEvents) { e.PullRequest = true }, (*webhook_model.Webhook).HasPullRequestEvent},
	{"pr:to_ref_updated", func(e *webhook_module.HookEvents) { e.PullRequest = true }, (*webhook_model.Webhook).HasPullRequestEvent},
	{"pr:merged", func(e *webhook_module.HookEvents) { e.PullRequest = true }, (*webhook_model.Webhook).HasPullRequestEvent},
	{"pr:declined", func(e *webhook_module.HookEvents) { e.PullRequest = true }, (*webhook_model.Webhook).HasPullRequestEvent},
	{"pr:from_ref_updated", func(e *webhook_module.HookEvents) { e.PullRequestSync = true }, (*webhook_model.Webhook).HasPullRequestSyncEvent},
	{"pr:reviewer:updated", func(e *webhook_module.HookEvents) { e.PullRequestReviewRequest = true }, (*webhook_model.Webhook).HasPullRequestReviewRequestEvent},
	{"pr:reviewer:approved", func(e *webhook_module.HookEvents) { e.PullRequestReview = true }, (*webhook_model.Webhook).HasPullRequestApprovedEvent},
	{"pr:reviewer:needs_work", func(e *webhook_module.HookEvents) { e.PullRequestReview = true }, (*webhook_model.Webhook).HasPullRequestRejectedEvent},
	{"pr:reviewer:changes_requested", func(e *webhook_module.HookEvents) { e.PullRequestReview = true }, (*webhook_model.Webhook).HasPullRequestRejectedEvent},
	{"pr:comment:added", func(e *webhook_module.HookEvents) { e.PullRequestComment = true }, (*webhook_model.Webhook).HasPullRequestCommentEvent},
	{"pr:comment:edited", func(e *webhook_module.HookEvents) { e.PullRequestComment = true }, (*webhook_model.Webhook).HasPullRequestCommentEvent},
	{"pr:comment:deleted", func(e *webhook_module.HookEvents) { e.PullRequestComment = true }, (*webhook_model.Webhook).HasPullRequestCommentEvent},
}

// unmappedWebhookEvents are Bitbucket events gitdepo has no native event for; they are refused, never stored silently.
var unmappedWebhookEvents = []string{
	"repo:modified", "repo:comment:added", "repo:comment:edited", "repo:comment:deleted", "repo:secret_detected",
	"mirror:repo_synchronized", "pr:deleted", "pr:reviewer:unapproved",
}

func toWebhook(w *webhook_model.Webhook) *Webhook {
	out := &Webhook{
		ID:                      w.ID,
		Name:                    w.Name,
		CreatedDate:             w.CreatedUnix.AsTime().UnixMilli(),
		UpdatedDate:             w.UpdatedUnix.AsTime().UnixMilli(),
		Events:                  []string{},
		Configuration:           map[string]string{},
		URL:                     w.URL,
		Active:                  w.IsActive,
		ScopeType:               "repository",
		SslVerificationRequired: !setting.Webhook.SkipTLSVerify,
	}
	for _, e := range webhookEvents {
		if e.has(w) {
			out.Events = append(out.Events, e.key)
		}
	}
	return out
}

// webhookRequest is a create or update request; a field left out of an update keeps its value.
type webhookRequest struct {
	Name          *string            `json:"name"`
	URL           *string            `json:"url"`
	Events        []string           `json:"events"`
	Active        *bool              `json:"active"`
	Configuration map[string]*string `json:"configuration"`
	Credentials   *struct {
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"credentials"`
}

// apply checks the request and sets it on w; secretChanged and authorization (nil: unchanged) are what the update
// stores besides w's columns. On false it has answered 400.
func (req *webhookRequest) apply(ctx *context.APIContext, w *webhook_model.Webhook) (secretChanged bool, authorization *string, ok bool) {
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || len(name) > 255 || hasControl(name) {
			ctx.Error(http.StatusBadRequest, "", "A webhook name of at most 255 characters is required.")
			return false, nil, false
		}
		w.Name = name
	}
	if req.URL != nil {
		if !validation.IsValidURL(*req.URL) {
			ctx.Error(http.StatusBadRequest, "", "The webhook URL is not a valid http or https URL.")
			return false, nil, false
		}
		w.URL = *req.URL
	}
	if req.Events != nil {
		if len(req.Events) == 0 {
			ctx.Error(http.StatusBadRequest, "", "A webhook needs at least one event.")
			return false, nil, false
		}
		events := webhook_module.HookEvents{}
		for _, key := range req.Events {
			i := slices.IndexFunc(webhookEvents, func(e webhookEvent) bool { return e.key == key })
			switch {
			case i >= 0:
				webhookEvents[i].set(&events)
			case slices.Contains(unmappedWebhookEvents, key):
				ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("The webhook event '%s' is not supported by gitdepo.", key))
				return false, nil, false
			default:
				ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("'%s' is not a webhook event.", key))
				return false, nil, false
			}
		}
		filter := ""
		if w.HookEvent != nil {
			filter = w.BranchFilter
		}
		w.HookEvent = &webhook_module.HookEvent{ChooseEvents: true, HookEvents: events, BranchFilter: filter}
		if err := w.UpdateEvent(); err != nil {
			serverError(ctx, "UpdateEvent", err)
			return false, nil, false
		}
	}
	if req.Active != nil {
		w.IsActive = *req.Active
	}
	if secret, has := req.Configuration["secret"]; has {
		w.Secret, secretChanged = "", true
		if secret != nil {
			w.Secret = *secret
		}
	}
	if c := req.Credentials; c != nil {
		header := ""
		if c.Username != "" || c.Password != "" {
			if strings.Contains(c.Username, ":") || hasControl(c.Username) || hasControl(c.Password) {
				ctx.Error(http.StatusBadRequest, "", "The webhook credentials are not valid.")
				return false, nil, false
			}
			header = "Basic " + base64.StdEncoding.EncodeToString([]byte(c.Username+":"+c.Password))
		}
		authorization = &header
	}
	return secretChanged, authorization, true
}

// getRepoWebhook loads the webhook of the request's repository; on false it has answered 404.
func getRepoWebhook(ctx *context.APIContext) (*webhook_model.Webhook, bool) {
	id := ctx.ParamsInt64("webhookId")
	w, err := webhook_model.GetWebhookByRepoID(ctx, ctx.Repo().Repository.ID, id)
	if webhook_model.IsErrWebhookNotExist(err) {
		writeNotFound(ctx, exNoSuchWebhook, fmt.Sprintf("No webhook with id %s exists.", ctx.Params("webhookId")))
		return nil, false
	} else if err != nil {
		serverError(ctx, "GetWebhookByRepoID", err)
		return nil, false
	}
	return w, true
}

// ListWebhooks lists the repository's webhooks, oldest first.
func ListWebhooks(ctx *context.APIContext) {
	start, limit := pageParams(ctx)
	hooks := make([]*webhook_model.Webhook, 0, limit+1)
	opts := webhook_model.ListWebhookOptions{RepoID: ctx.Repo().Repository.ID}
	if err := db.GetEngine(ctx).Where(opts.ToConds()).OrderBy("id").Limit(limit+1, start).Find(&hooks); err != nil {
		serverError(ctx, "ListWebhooks", err)
		return
	}
	values := make([]*Webhook, 0, len(hooks))
	for _, w := range hooks {
		values = append(values, toWebhook(w))
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// GetWebhook answers one webhook of the repository.
func GetWebhook(ctx *context.APIContext) {
	if w, ok := getRepoWebhook(ctx); ok {
		ctx.JSON(http.StatusOK, toWebhook(w))
	}
}

// CreateWebhook creates a native webhook (gitdepo's JSON payload) for the Bitbucket events; 201.
func CreateWebhook(ctx *context.APIContext) {
	var req webhookRequest
	if !readJSON(ctx, &req) {
		return
	}
	if req.Name == nil || req.URL == nil || req.Events == nil {
		ctx.Error(http.StatusBadRequest, "", "A webhook needs a name, a URL and at least one event.")
		return
	}
	if err := webhook_service.CheckTypeEnabled(ctx, webhook_module.FORGEJO); err != nil {
		ctx.Error(http.StatusBadRequest, "", err.Error())
		return
	}
	w := &webhook_model.Webhook{
		RepoID:      ctx.Repo().Repository.ID,
		ContentType: webhook_model.ContentTypeJSON,
		HTTPMethod:  http.MethodPost,
		IsActive:    true,
		Type:        webhook_module.FORGEJO,
	}
	_, authorization, ok := req.apply(ctx, w)
	if !ok {
		return
	}
	header := ""
	if authorization != nil {
		header = *authorization
	}
	if err := webhook_model.CreateWebhook(ctx, w, header); err != nil {
		serverError(ctx, "CreateWebhook", err)
		return
	}
	ctx.JSON(http.StatusCreated, toWebhook(w))
}

// UpdateWebhook changes the fields the request names; events replace the webhook's events.
func UpdateWebhook(ctx *context.APIContext) {
	var req webhookRequest
	if !readJSON(ctx, &req) {
		return
	}
	w, ok := getRepoWebhook(ctx)
	if !ok {
		return
	}
	secretChanged, authorization, ok := req.apply(ctx, w)
	if !ok {
		return
	}
	if authorization != nil {
		w.SetHeaderAuthorization(*authorization)
	}
	if err := webhook_model.UpdateWebhook(ctx, w, secretChanged, authorization != nil); err != nil {
		serverError(ctx, "UpdateWebhook", err)
		return
	}
	if w, ok = getRepoWebhook(ctx); ok {
		ctx.JSON(http.StatusOK, toWebhook(w))
	}
}

// DeleteWebhook deletes a webhook of the repository; 204.
func DeleteWebhook(ctx *context.APIContext) {
	err := webhook_model.DeleteWebhookByRepoID(ctx, ctx.Repo().Repository.ID, ctx.ParamsInt64("webhookId"))
	if webhook_model.IsErrWebhookNotExist(err) {
		writeNotFound(ctx, exNoSuchWebhook, fmt.Sprintf("No webhook with id %s exists.", ctx.Params("webhookId")))
		return
	} else if err != nil {
		serverError(ctx, "DeleteWebhookByRepoID", err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
