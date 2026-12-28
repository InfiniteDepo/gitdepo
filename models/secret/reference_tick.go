// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secret

import (
	"context"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// ReferenceTick releases a secret reference to one job of one workflow file of a repository: without one, a job gets
// an empty value. TickedBlob is the git blob of the workflow file on the default branch when it was ticked and
// ProtectedBlob the last one a run on a protected branch had: a run from anywhere else is released only for a
// workflow file equal to one of them.
type ReferenceTick struct {
	ID            int64
	RepoID        int64              `xorm:"UNIQUE(tick) NOT NULL"`
	WorkflowPath  string             `xorm:"VARCHAR(255) UNIQUE(tick) NOT NULL"`
	JobID         string             `xorm:"VARCHAR(255) UNIQUE(tick) NOT NULL"`
	SecretID      int64              `xorm:"UNIQUE(tick) INDEX NOT NULL"`
	TickedBlob    string             `xorm:"VARCHAR(64) NOT NULL"`
	ProtectedBlob string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	TickedBy      int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix   timeutil.TimeStamp `xorm:"created NOT NULL"`
}

// TableName is secret_reference_tick.
func (ReferenceTick) TableName() string { return "secret_reference_tick" }

func init() { db.RegisterModel(new(ReferenceTick)) }

// FindReferencesForRepo returns the secret references a job of repo can get: the repository's own (its environments'
// too) and those of its owner and its project.
func FindReferencesForRepo(ctx context.Context, repo *repo_model.Repository) ([]*Secret, error) {
	var rows, refs []*Secret
	err := db.GetEngine(ctx).Where(builder.Eq{"repo_id": repo.ID}.Or(
		builder.Eq{"repo_id": 0, "owner_id": repo.OwnerID}.And(builder.In("group_id", 0, repo.GroupID)),
	)).OrderBy("repo_id DESC, group_id DESC, name, id").Find(&rows)
	for _, s := range rows {
		if s.Reference != nil {
			refs = append(refs, s)
		}
	}
	return refs, err
}

// GetTick returns the tick of the secret for the job of the workflow file of the repository, nil without one.
func GetTick(ctx context.Context, repoID int64, workflowPath, jobID string, secretID int64) (*ReferenceTick, error) {
	t := new(ReferenceTick)
	has, err := db.GetEngine(ctx).Where(builder.Eq{"repo_id": repoID, "workflow_path": workflowPath, "job_id": jobID, "secret_id": secretID}).Get(t)
	if err != nil || !has {
		return nil, err
	}
	return t, nil
}

// FindTicks returns the ticks that match cond, with the columns of secret_reference_tick.
func FindTicks(ctx context.Context, cond builder.Cond) ([]*ReferenceTick, error) {
	var ticks []*ReferenceTick
	return ticks, db.GetEngine(ctx).Where(cond).OrderBy("repo_id, workflow_path, job_id, id").Find(&ticks)
}

func recordTick(ctx context.Context, action string, repo *repo_model.Repository, s *Secret, t *ReferenceTick) error {
	level := "repo"
	if s.RepoID == 0 && s.GroupID != 0 {
		level = "project"
	} else if s.RepoID == 0 {
		level = "org"
	}
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, OwnerID: repo.OwnerID, GroupID: repo.GroupID, RepoID: repo.ID,
		TargetType: "actions_secret", TargetID: s.ID, TargetName: s.Name,
		Data: map[string]any{"name": s.Name, "workflow": t.WorkflowPath, "job": t.JobID, "blob": t.TickedBlob, "level": level},
	})
}

// Tick releases the reference s to the job of the workflow file of repo, whose blob on the default branch is blob,
// and records it; an earlier tick of the cell is replaced. The caller checked that doerID may tick s.
func Tick(ctx context.Context, repo *repo_model.Repository, s *Secret, workflowPath, jobID, blob string, doerID int64) error {
	t := &ReferenceTick{RepoID: repo.ID, WorkflowPath: workflowPath, JobID: jobID, SecretID: s.ID, TickedBlob: blob, TickedBy: doerID}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := db.GetEngine(ctx).Where(builder.Eq{"repo_id": repo.ID, "workflow_path": workflowPath, "job_id": jobID, "secret_id": s.ID}).Delete(new(ReferenceTick)); err != nil {
			return err
		}
		if err := db.Insert(ctx, t); err != nil {
			return err
		}
		return recordTick(ctx, "repo.actions_secret.ticked", repo, s, t)
	})
}

// Untick deletes the tick and records it.
func Untick(ctx context.Context, repo *repo_model.Repository, s *Secret, t *ReferenceTick) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if n, err := db.GetEngine(ctx).ID(t.ID).Delete(new(ReferenceTick)); err != nil || n == 0 {
			return err
		}
		return recordTick(ctx, "repo.actions_secret.unticked", repo, s, t)
	})
}

// SetTickProtectedBlob notes the workflow blob of a run on a protected branch.
func SetTickProtectedBlob(ctx context.Context, t *ReferenceTick, blob string) error {
	if t.ProtectedBlob == blob {
		return nil
	}
	t.ProtectedBlob = blob
	_, err := db.GetEngine(ctx).ID(t.ID).Cols("protected_blob").Update(t)
	return err
}

// DropUninheritedTicks deletes the ticks of repo for references it no longer gets, after it moved to another owner or
// project.
func DropUninheritedTicks(ctx context.Context, repo *repo_model.Repository) error {
	refs, err := FindReferencesForRepo(ctx, repo)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(refs))
	for _, s := range refs {
		ids = append(ids, s.ID)
	}
	_, err = db.GetEngine(ctx).Where(builder.Eq{"repo_id": repo.ID}.And(builder.NotIn("secret_id", ids))).Delete(new(ReferenceTick))
	return err
}

// DeleteTicksOfSecret deletes the ticks of a secret that is deleted or no longer the reference that was ticked.
func DeleteTicksOfSecret(ctx context.Context, secretID int64) error {
	_, err := db.GetEngine(ctx).Where(builder.Eq{"secret_id": secretID}).Delete(new(ReferenceTick))
	return err
}

// DeleteTicksWithoutSecret deletes the ticks whose secret is gone, after secrets were deleted in bulk (with their
// organization, project, environment or user).
func DeleteTicksWithoutSecret(ctx context.Context) error {
	_, err := db.GetEngine(ctx).Where("NOT EXISTS (SELECT 1 FROM secret WHERE secret.id = secret_reference_tick.secret_id)").Delete(new(ReferenceTick))
	return err
}
