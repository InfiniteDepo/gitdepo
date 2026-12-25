// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package convert

import (
	"context"
	"strconv"

	codescan_model "forgejo.org/models/codescan"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
)

// DismissReasonCodes maps GitHub's code scanning dismissal reasons to the stored codes.
var DismissReasonCodes = map[string]string{"false positive": "false_positive", "won't fix": "wont_fix", "used in tests": "used_in_tests"}

// ToCodeScanningAlerts converts alerts of one repository (one query for the users who dismissed them).
func ToCodeScanningAlerts(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, alerts []*codescan_model.Alert) ([]*api.CodeScanningAlert, error) {
	var userIDs []int64
	for _, a := range alerts {
		if a.DismissedByID != 0 {
			userIDs = append(userIDs, a.DismissedByID)
		}
	}
	users, err := user_model.GetUsersByIDsWithBots(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	reasonNames := make(map[string]string, len(DismissReasonCodes))
	for name, code := range DismissReasonCodes {
		reasonNames[code] = name
	}
	list := make([]*api.CodeScanningAlert, 0, len(alerts))
	for _, a := range alerts {
		n := strconv.FormatInt(a.Index, 10)
		r := &api.CodeScanningAlert{
			Number: a.Index, CreatedAt: a.CreatedUnix.AsTime(), UpdatedAt: a.UpdatedUnix.AsTime(),
			URL: repo.APIURL() + "/code-scanning/alerts/" + n, HTMLURL: repo.HTMLURL() + "/security/code-scanning/" + n,
			State: a.State, FirstSeenCommitSHA: a.FirstSeenCommit,
			Rule: api.CodeScanningAlertRule{ID: a.RuleID, Name: a.RuleName, Description: a.RuleDescription, Severity: a.Level},
			Tool: api.CodeScanningAnalysisTool{Name: a.ToolName, Version: a.ToolVersion},
			MostRecentInstance: api.CodeScanningAlertInstance{
				Ref: a.Ref, CommitSHA: a.CommitSHA, Message: api.CodeScanningAlertMessage{Text: a.Message},
				Location: api.CodeScanningAlertLocation{Path: a.Path, StartLine: a.StartLine, EndLine: a.EndLine, StartColumn: a.StartColumn, EndColumn: a.EndColumn},
			},
		}
		if a.SecuritySeverity != "" {
			r.Rule.SecuritySeverityLevel = &a.SecuritySeverity
		}
		if a.State == codescan_model.StateFixed {
			r.FixedCommitSHA = &a.FixedCommit
			t := a.FixedUnix.AsTime()
			r.FixedAt = &t
		}
		if a.State == codescan_model.StateDismissed {
			reason, comment, t := reasonNames[a.DismissedReason], a.DismissedComment, a.DismissedUnix.AsTime()
			r.DismissedReason, r.DismissedComment, r.DismissedAt = &reason, &comment, &t
			if a.DismissedByID != 0 {
				_, u := user_model.GetUserFromMap(a.DismissedByID, users)
				r.DismissedBy = ToUser(ctx, u, doer)
			}
		}
		list = append(list, r)
	}
	return list, nil
}
