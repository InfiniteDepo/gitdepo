// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"bytes"
	"context"
	"slices"
	"sync"

	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	user_model "forgejo.org/models/user"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/util"

	act_model "code.forgejo.org/forgejo/runner/v13/act/model"
	"xorm.io/builder"
)

// TickJob is a job of a workflow file on the default branch of a repository.
type TickJob struct{ WorkflowPath, JobID string }

// TickCell is whether a secret reference is ticked for a job, and whether the viewer may change it.
type TickCell struct {
	SecretID        int64
	Ticked, CanTick bool
}

// TickRow is a job with a cell per reference; Missing marks a ticked job that is no longer on the default branch.
type TickRow struct {
	TickJob
	Missing bool
	Cells   []TickCell
}

// TickTable is the "Key Vault access" table of a repository: its jobs and the references it can use.
type TickTable struct {
	Secrets []*secret_model.Secret
	Rows    []TickRow
}

// ListTickJobs returns the jobs of the workflow files on the default branch of repo.
func ListTickJobs(ctx context.Context, repo *repo_model.Repository) ([]TickJob, error) {
	if repo.IsEmpty {
		return nil, nil
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer gitRepo.Close()
	commit, err := gitRepo.GetBranchCommit(repo.DefaultBranch)
	if err != nil {
		return nil, nil //nolint:nilerr // no default branch yet
	}
	dir, entries, err := actions_module.ListWorkflows(commit)
	if err != nil {
		return nil, err
	}
	var jobs []TickJob
	for _, entry := range entries {
		content, err := actions_module.GetContentFromEntry(entry)
		if err != nil {
			return nil, err
		}
		wf, err := act_model.ReadWorkflow(bytes.NewReader(content), false)
		if err != nil {
			continue // not a workflow that runs
		}
		ids := wf.GetJobIDs()
		slices.Sort(ids)
		for _, id := range ids {
			jobs = append(jobs, TickJob{WorkflowPath: dir + "/" + entry.Name(), JobID: id})
		}
	}
	return jobs, nil
}

// MayTickReference tells if doer may tick the reference s for a job of repo, which doer administers (the caller checked
// that, and that the credential is the user's own): the repository's own reference, yes; a reference of its
// organization or project only as an acting owner of the organization or a site admin (of a user's: that user).
func MayTickReference(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, s *secret_model.Secret) (bool, error) {
	return tickRights(ctx, doer, repo)(s)
}

// tickRights returns the decision of MayTickReference for the references of repo. It asks who doer is to the owner
// at most once, and only when a reference of the owner or a project is asked about.
func tickRights(ctx context.Context, doer *user_model.User, repo *repo_model.Repository) func(s *secret_model.Secret) (bool, error) {
	if doer == nil || doer.ID <= 0 || doer.IsAccessTokenBot() {
		return func(*secret_model.Secret) (bool, error) { return false, nil }
	}
	actsAsOwner := sync.OnceValues(func() (bool, error) {
		if doer.IsAdmin {
			return true, nil
		}
		if err := repo.LoadOwner(ctx); err != nil {
			return false, err
		}
		if !repo.Owner.IsOrganization() {
			return doer.ID == repo.OwnerID, nil
		}
		return organization.OrgFromUser(repo.Owner).IsActingOwner(ctx, doer)
	})
	return func(s *secret_model.Secret) (bool, error) {
		if s.RepoID == repo.ID {
			return true, nil
		}
		if s.RepoID != 0 || s.OwnerID != repo.OwnerID {
			return false, nil
		}
		return actsAsOwner()
	}
}

// LoadTickTable returns the table of repo as doer sees it.
func LoadTickTable(ctx context.Context, doer *user_model.User, repo *repo_model.Repository) (*TickTable, error) {
	refs, err := secret_model.FindReferencesForRepo(ctx, repo)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	jobs, err := ListTickJobs(ctx, repo)
	if err != nil {
		return nil, err
	}
	ticks, err := secret_model.FindTicks(ctx, builder.Eq{"repo_id": repo.ID})
	if err != nil {
		return nil, err
	}
	table := &TickTable{Secrets: refs}
	for _, j := range jobs {
		table.Rows = append(table.Rows, TickRow{TickJob: j})
	}
	for _, t := range ticks { // a ticked job that left the default branch can still be unticked
		if !slices.ContainsFunc(table.Rows, func(r TickRow) bool { return r.WorkflowPath == t.WorkflowPath && r.JobID == t.JobID }) {
			table.Rows = append(table.Rows, TickRow{TickJob: TickJob{WorkflowPath: t.WorkflowPath, JobID: t.JobID}, Missing: true})
		}
	}
	mayTick := tickRights(ctx, doer, repo)
	may := make([]bool, len(refs))
	for i, s := range refs {
		if may[i], err = mayTick(s); err != nil {
			return nil, err
		}
	}
	for r := range table.Rows {
		row := &table.Rows[r]
		for i, s := range refs {
			row.Cells = append(row.Cells, TickCell{SecretID: s.ID, CanTick: may[i] && !row.Missing, Ticked: slices.ContainsFunc(ticks, func(t *secret_model.ReferenceTick) bool {
				return t.SecretID == s.ID && t.WorkflowPath == row.WorkflowPath && t.JobID == row.JobID
			})})
		}
	}
	return table, nil
}

// TickReference releases the reference secretID to the job of the workflow file on the default branch of repo. A
// reference the repository can't use, or a job that is not on the default branch, is util.ErrNotExist; a reference
// doer may not tick is util.ErrPermissionDenied.
func TickReference(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, secretID int64, workflowPath, jobID string) error {
	refs, err := secret_model.FindReferencesForRepo(ctx, repo)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(refs, func(s *secret_model.Secret) bool { return s.ID == secretID })
	if i < 0 {
		return util.ErrNotExist
	}
	if ok, err := MayTickReference(ctx, doer, repo, refs[i]); err != nil {
		return err
	} else if !ok {
		return util.ErrPermissionDenied
	}
	jobs, err := ListTickJobs(ctx, repo)
	if err != nil {
		return err
	}
	j := slices.IndexFunc(jobs, func(j TickJob) bool { return j.WorkflowPath == workflowPath && j.JobID == jobID })
	if j < 0 {
		return util.ErrNotExist
	}
	return secret_model.Tick(ctx, repo, refs[i], workflowPath, jobID, doer.ID)
}

// UntickReference takes the tick of the cell away; anyone who administers the repository may. No tick is
// util.ErrNotExist.
func UntickReference(ctx context.Context, repo *repo_model.Repository, secretID int64, workflowPath, jobID string) error {
	t, err := secret_model.GetTick(ctx, repo.ID, workflowPath, jobID, secretID)
	if err != nil {
		return err
	} else if t == nil {
		return util.ErrNotExist
	}
	return untick(ctx, repo, t)
}

func untick(ctx context.Context, repo *repo_model.Repository, t *secret_model.ReferenceTick) error {
	s, has, err := db.GetByID[secret_model.Secret](ctx, t.SecretID)
	if err != nil {
		return err
	} else if !has {
		s = &secret_model.Secret{ID: t.SecretID}
	}
	return secret_model.Untick(ctx, repo, s, t)
}

// LevelTick is a tick of a reference of an organization or a project, with the repository whose job it is for.
type LevelTick struct {
	*secret_model.ReferenceTick
	Repo *repo_model.Repository
}

// FindLevelTicks returns the ticks of the references of an organization (groupID 0) or a project, by secret ID.
func FindLevelTicks(ctx context.Context, ownerID, groupID int64) (map[int64][]LevelTick, error) {
	ticks, err := secret_model.FindTicks(ctx, builder.In("secret_id", builder.Select("id").From("secret").Where(builder.Eq{"owner_id": ownerID, "group_id": groupID, "repo_id": 0})))
	if err != nil || len(ticks) == 0 {
		return nil, err
	}
	ids := make([]int64, 0, len(ticks))
	for _, t := range ticks {
		ids = append(ids, t.RepoID)
	}
	repos, err := repo_model.GetRepositoriesMapByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	res := map[int64][]LevelTick{}
	for _, t := range ticks {
		if repo := repos[t.RepoID]; repo != nil {
			res[t.SecretID] = append(res[t.SecretID], LevelTick{t, repo})
		}
	}
	return res, nil
}

// UntickLevelTick takes away the tick tickID of a reference of the organization (groupID 0) or the project; a tick of
// another level is util.ErrNotExist.
func UntickLevelTick(ctx context.Context, ownerID, groupID, tickID int64) error {
	ticks, err := secret_model.FindTicks(ctx, builder.Eq{"id": tickID})
	if err != nil {
		return err
	} else if len(ticks) == 0 {
		return util.ErrNotExist
	}
	if _, err := secret_model.GetSecretByID(ctx, ownerID, groupID, 0, ticks[0].SecretID); err != nil {
		return err
	}
	repo, err := repo_model.GetRepositoryByID(ctx, ticks[0].RepoID)
	if err != nil {
		return err
	}
	return untick(ctx, repo, ticks[0])
}
