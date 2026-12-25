// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package convert

import (
	"context"

	actions_model "forgejo.org/models/actions"
	repo_model "forgejo.org/models/repo"
	api "forgejo.org/modules/structs"
)

// ToRequiredWorkflows converts required workflows, with the names of their repositories (a repository that is gone
// or hidden is left out, so a missing source shows as "").
func ToRequiredWorkflows(ctx context.Context, rws []*actions_model.RequiredWorkflow) ([]*api.RequiredWorkflow, error) {
	var ids []int64
	for _, rw := range rws {
		ids = append(ids, rw.RepoID)
		ids = append(ids, rw.TargetRepoIDs...)
	}
	repos, err := repo_model.GetRepositoriesMapByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	// within the organization by name, instance-wide by full name
	name := func(rw *actions_model.RequiredWorkflow, id int64) string {
		if r, ok := repos[id]; !ok {
			return ""
		} else if rw.OwnerID == 0 {
			return r.FullName()
		} else if r.OwnerID == rw.OwnerID {
			return r.Name
		}
		return ""
	}
	out := make([]*api.RequiredWorkflow, 0, len(rws))
	for _, rw := range rws {
		targets := make([]string, 0, len(rw.TargetRepoIDs))
		for _, id := range rw.TargetRepoIDs {
			if n := name(rw, id); n != "" {
				targets = append(targets, n)
			}
		}
		branches := rw.BranchPatterns
		if branches == nil {
			branches = []string{}
		}
		out = append(out, &api.RequiredWorkflow{
			ID: rw.ID, Name: rw.Name, Repository: name(rw, rw.RepoID), Path: rw.Path, Ref: rw.Ref,
			Target: actions_model.RequiredWorkflowTargetNames[rw.TargetType], TargetRepositories: targets,
			TargetPattern: rw.TargetPattern, BranchPatterns: branches, CheckContext: rw.CheckContext(), Created: rw.Created.AsTime(),
		})
	}
	return out, nil
}
