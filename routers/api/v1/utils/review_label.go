// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package utils

import (
	"errors"
	"fmt"
	"net/http"

	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
)

// WriteReviewLabels answers the labels.
func WriteReviewLabels(ctx *context.APIContext, labels []*issues_model.ReviewLabel, err error) {
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "ReviewLabels", err)
		return
	}
	apiLabels, err := convert.ToReviewLabels(ctx, labels)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "ToReviewLabels", err)
		return
	}
	ctx.JSON(http.StatusOK, apiLabels)
}

// SaveReviewLabel creates (id 0) or replaces the label id of the organization ownerID (repoID 0) or of the
// repository repoID from the form; teams are looked up in the organization orgID (0: none).
func SaveReviewLabel(ctx *context.APIContext, ownerID, repoID, orgID, id int64) {
	form := web.GetForm(ctx).(*api.ReviewLabelOption)
	if id != 0 {
		if _, err := issues_model.GetOwnReviewLabel(ctx, ownerID, repoID, id); err != nil {
			reviewLabelError(ctx, err)
			return
		}
	}
	l := &issues_model.ReviewLabel{
		ID: id, OwnerID: ownerID, RepoID: repoID, Name: form.Name, MinValue: form.MinValue, MaxValue: form.MaxValue,
		Veto: form.Veto, ResetOnPush: form.ResetOnPush,
	}
	for _, v := range form.Voters {
		if v == nil {
			ctx.Error(http.StatusUnprocessableEntity, "", errors.New("voters must not be null"))
			return
		}
		if len(form.Voters) > 2*git_model.MaxReviewLabelValue+1 || len(v.Usernames)+len(v.Teams) > issues_model.MaxReviewLabelVoters {
			ctx.Error(http.StatusUnprocessableEntity, "", fmt.Errorf("voters list each value once, with at most %d users and teams", issues_model.MaxReviewLabelVoters))
			return
		}
		voters := issues_model.ReviewLabelVoters{Value: v.Value}
		var err error
		if voters.UserIDs, err = user_model.GetUserIDsByNames(ctx, v.Usernames, false); err != nil {
			reviewLabelError(ctx, err)
			return
		}
		if len(v.Teams) > 0 && orgID == 0 {
			ctx.Error(http.StatusUnprocessableEntity, "", errors.New("only an organization has teams"))
			return
		}
		if voters.TeamIDs, err = organization.GetTeamIDsByNames(ctx, orgID, v.Teams, false); err != nil {
			reviewLabelError(ctx, err)
			return
		}
		l.Voters = append(l.Voters, voters)
	}
	if err := issues_model.SaveReviewLabel(ctx, l, orgID); err != nil {
		reviewLabelError(ctx, err)
		return
	}
	apiLabels, err := convert.ToReviewLabels(ctx, []*issues_model.ReviewLabel{l})
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "ToReviewLabels", err)
		return
	}
	status := http.StatusOK
	if id == 0 {
		status = http.StatusCreated
	}
	ctx.JSON(status, apiLabels[0])
}

// DeleteReviewLabel deletes the label id of the organization ownerID (repoID 0) or of the repository repoID.
func DeleteReviewLabel(ctx *context.APIContext, ownerID, repoID, id int64) {
	if err := issues_model.DeleteReviewLabel(ctx, ownerID, repoID, id); err != nil {
		reviewLabelError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

func reviewLabelError(ctx *context.APIContext, err error) {
	switch {
	case user_model.IsErrUserNotExist(err), organization.IsErrTeamNotExist(err), errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err)
	case errors.Is(err, util.ErrAlreadyExist):
		ctx.Error(http.StatusConflict, "", err)
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	default:
		ctx.Error(http.StatusInternalServerError, "ReviewLabel", err)
	}
}
