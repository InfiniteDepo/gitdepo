// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	linearglob "forgejo.org/modules/glob"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// RequiredWorkflowTarget selects the repositories a required workflow applies to.
type RequiredWorkflowTarget int

const (
	RequiredWorkflowTargetAll      RequiredWorkflowTarget = iota // every repository of the owner
	RequiredWorkflowTargetSelected                               // the repositories in TargetRepoIDs
	RequiredWorkflowTargetPattern                                // the repositories whose name matches TargetPattern
)

// RequiredWorkflowTargetNames are the names of the targets in the API and the forms.
var RequiredWorkflowTargetNames = map[RequiredWorkflowTarget]string{
	RequiredWorkflowTargetAll:      "all",
	RequiredWorkflowTargetSelected: "selected",
	RequiredWorkflowTargetPattern:  "pattern",
}

// ParseRequiredWorkflowTarget returns the target named name ("" is all).
func ParseRequiredWorkflowTarget(name string) (RequiredWorkflowTarget, bool) {
	if name == "" {
		return RequiredWorkflowTargetAll, true
	}
	for t, n := range RequiredWorkflowTargetNames {
		if n == name {
			return t, true
		}
	}
	return 0, false
}

// MaxRequiredWorkflows bounds the required workflows of one owner: each adds a run to every pull request event.
const MaxRequiredWorkflows = 20

// Bounds of the lists and texts of one required workflow (the text columns hold 255 characters).
const (
	MaxRequiredWorkflowBranchPatterns = 50
	MaxRequiredWorkflowTargetRepos    = 1000
	maxRequiredWorkflowText           = 255
)

// RequiredWorkflow is a workflow file of a repository of an organization (OwnerID) that runs on the pull requests of the repositories it targets, in their context, and must pass before they merge.
type RequiredWorkflow struct {
	ID             int64                  `xorm:"pk autoincr"`
	OwnerID        int64                  `xorm:"index unique(owner_name) NOT NULL DEFAULT 0"`
	Name           string                 `xorm:"unique(owner_name) NOT NULL"` // the stable check name
	RepoID         int64                  `xorm:"index NOT NULL"`              // the repository the file is read from
	Path           string                 `xorm:"NOT NULL"`                    // e.g. .forgejo/workflows/licence.yml
	Ref            string                 `xorm:"NOT NULL"`                    // refs/heads/<branch>, refs/tags/<tag> or a full commit ID
	TargetType     RequiredWorkflowTarget `xorm:"NOT NULL DEFAULT 0"`
	TargetRepoIDs  []int64                `xorm:"JSON TEXT"`
	TargetPattern  string
	BranchPatterns []string `xorm:"JSON TEXT"` // the base branches it applies to; none = every branch
	CreatorID      int64
	Created        timeutil.TimeStamp `xorm:"created"`
}

func init() {
	db.RegisterModel(new(RequiredWorkflow))
}

var (
	requiredWorkflowNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)
	fullCommitIDRe         = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// IsFullCommitID reports whether ref is a full SHA-1 or SHA-256 commit ID.
func IsFullCommitID(ref string) bool {
	return fullCommitIDRe.MatchString(ref)
}

// CheckContext is the commit status context pattern that the jobs of the required workflow's runs report under.
func (rw *RequiredWorkflow) CheckContext() string {
	return rw.Name + " / * (required)"
}

// Validate checks the fields that don't need the database or git.
func (rw *RequiredWorkflow) Validate() error {
	if !requiredWorkflowNameRe.MatchString(rw.Name) {
		return util.NewInvalidArgumentErrorf("the name must be 1 to 64 letters, digits, spaces, dots, dashes or underscores, starting with a letter or digit")
	}
	if len(rw.Path) > maxRequiredWorkflowText || len(rw.Ref) > maxRequiredWorkflowText || len(rw.TargetPattern) > maxRequiredWorkflowText {
		return util.NewInvalidArgumentErrorf("the path, the ref and the repository name pattern hold at most %d characters", maxRequiredWorkflowText)
	}
	if len(rw.BranchPatterns) > MaxRequiredWorkflowBranchPatterns || len(rw.TargetRepoIDs) > MaxRequiredWorkflowTargetRepos {
		return util.NewInvalidArgumentErrorf("at most %d branch patterns and %d selected repositories", MaxRequiredWorkflowBranchPatterns, MaxRequiredWorkflowTargetRepos)
	}
	if p := path.Clean(rw.Path); p != rw.Path || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "..") ||
		!(strings.HasSuffix(p, ".yml") || strings.HasSuffix(p, ".yaml")) {
		return util.NewInvalidArgumentErrorf("the path must be a relative path to a .yml or .yaml file")
	}
	if !IsFullCommitID(rw.Ref) {
		name, ok := strings.CutPrefix(rw.Ref, "refs/heads/")
		if !ok {
			name, ok = strings.CutPrefix(rw.Ref, "refs/tags/")
		}
		// git's check-ref-format rules: no control characters, "..", "@{" and the like
		if !ok || name == "" || !git.IsValidRefPattern(name) || strings.HasPrefix(name, "-") {
			return util.NewInvalidArgumentErrorf("the ref must be refs/heads/<branch>, refs/tags/<tag> or a full commit ID")
		}
	}
	switch rw.TargetType {
	case RequiredWorkflowTargetAll:
	case RequiredWorkflowTargetSelected:
		if len(rw.TargetRepoIDs) == 0 {
			return util.NewInvalidArgumentErrorf("select at least one repository")
		}
	case RequiredWorkflowTargetPattern:
		if _, err := linearglob.CompileExact(rw.TargetPattern); err != nil || rw.TargetPattern == "" {
			return util.NewInvalidArgumentErrorf("invalid repository name pattern")
		}
	default:
		return util.NewInvalidArgumentErrorf("invalid target")
	}
	for _, p := range rw.BranchPatterns {
		if _, err := linearglob.CompileExact(p); err != nil || p == "" || len(p) > maxRequiredWorkflowText {
			return util.NewInvalidArgumentErrorf("invalid branch pattern %q", p)
		}
	}
	return nil
}

// AppliesTo reports whether the required workflow applies to pull requests into branch of repo.
func (rw *RequiredWorkflow) AppliesTo(repo *repo_model.Repository, branch string) bool {
	return rw.appliesToRepo(repo.OwnerID, repo.ID, repo.LowerName) && rw.appliesToBranch(branch)
}

func (rw *RequiredWorkflow) appliesToRepo(ownerID, repoID int64, lowerName string) bool {
	if rw.OwnerID == 0 || rw.OwnerID != ownerID {
		return false
	}
	switch rw.TargetType {
	case RequiredWorkflowTargetAll:
		return true
	case RequiredWorkflowTargetSelected:
		return slices.Contains(rw.TargetRepoIDs, repoID)
	case RequiredWorkflowTargetPattern:
		gp, err := linearglob.CompileExact(strings.ToLower(rw.TargetPattern))
		return err == nil && gp.MatchString(lowerName)
	}
	return false
}

func (rw *RequiredWorkflow) appliesToBranch(branch string) bool {
	if len(rw.BranchPatterns) == 0 {
		return true
	}
	for _, p := range rw.BranchPatterns {
		if gp, err := linearglob.CompileExact(p); err == nil && gp.MatchString(branch) {
			return true
		}
	}
	return false
}

// ErrRequiredWorkflowRename refuses a rename that would stop the required workflow Name from applying.
type ErrRequiredWorkflowRename struct{ Name string }

func (e ErrRequiredWorkflowRename) Error() string {
	return fmt.Sprintf("the rename would stop the required workflow %q from applying", e.Name)
}

func (e ErrRequiredWorkflowRename) Unwrap() error { return util.ErrPermissionDenied }

// CheckRequiredWorkflowRename returns ErrRequiredWorkflowRename when renaming repo to newName ("" keeps the name) or
// its branch from to to ("" for no branch rename) would stop a required workflow of its owner from applying.
func CheckRequiredWorkflowRename(ctx context.Context, repo *repo_model.Repository, newName, from, to string) error {
	var rws []*RequiredWorkflow
	if err := db.GetEngine(ctx).Where(builder.Eq{"owner_id": repo.OwnerID}).OrderBy("id").Find(&rws); err != nil {
		return err
	}
	for _, rw := range rws {
		if !rw.appliesToRepo(repo.OwnerID, repo.ID, repo.LowerName) {
			continue
		}
		if newName != "" && !rw.appliesToRepo(repo.OwnerID, repo.ID, strings.ToLower(newName)) ||
			from != "" && rw.appliesToBranch(from) && !rw.appliesToBranch(to) {
			return ErrRequiredWorkflowRename{Name: rw.Name}
		}
	}
	return nil
}

// FindRequiredWorkflows lists the required workflows of the organization ownerID.
func FindRequiredWorkflows(ctx context.Context, ownerID int64) ([]*RequiredWorkflow, error) {
	rws := make([]*RequiredWorkflow, 0, 4)
	return rws, db.GetEngine(ctx).Where(builder.Eq{"owner_id": ownerID}).OrderBy("name, id").Find(&rws)
}

// MatchRequiredWorkflows returns the required workflows of the repository's owner that apply to pull requests into
// branch of repo.
func MatchRequiredWorkflows(ctx context.Context, repo *repo_model.Repository, branch string) ([]*RequiredWorkflow, error) {
	var all []*RequiredWorkflow
	if err := db.GetEngine(ctx).Where(builder.Eq{"owner_id": repo.OwnerID}).OrderBy("id").Find(&all); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(rw *RequiredWorkflow) bool { return !rw.AppliesTo(repo, branch) }), nil
}

// GetRequiredWorkflow returns the required workflow id of ownerID.
func GetRequiredWorkflow(ctx context.Context, ownerID, id int64) (*RequiredWorkflow, error) {
	rw := &RequiredWorkflow{}
	has, err := db.GetEngine(ctx).Where(builder.Eq{"id": id, "owner_id": ownerID}).Get(rw)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("required workflow does not exist")
	}
	return rw, nil
}

// GetRequiredWorkflowByID returns the required workflow id of any owner.
func GetRequiredWorkflowByID(ctx context.Context, id int64) (*RequiredWorkflow, error) {
	rw := &RequiredWorkflow{}
	has, err := db.GetEngine(ctx).ID(id).Get(rw)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("required workflow does not exist")
	}
	return rw, nil
}

func recordRequiredWorkflow(ctx context.Context, actions audit_model.LevelActions, rw *RequiredWorkflow) error {
	return repo_model.RecordScoped(ctx, actions, rw.OwnerID, 0, 0, audit_model.Event{
		TargetType: "actions_required_workflow", TargetID: rw.ID, TargetName: rw.Name,
		Data: map[string]any{
			"repo_id": rw.RepoID, "path": rw.Path, "ref": rw.Ref, "target": int(rw.TargetType),
			"target_repo_ids": rw.TargetRepoIDs, "target_pattern": rw.TargetPattern, "branch_patterns": rw.BranchPatterns,
		},
	})
}

// InsertRequiredWorkflow stores a validated required workflow; its source and targets are checked by the caller.
func InsertRequiredWorkflow(ctx context.Context, rw *RequiredWorkflow) error {
	if rw.OwnerID == 0 {
		return util.NewInvalidArgumentErrorf("a required workflow belongs to an organization")
	}
	if err := rw.Validate(); err != nil {
		return err
	}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		e := db.GetEngine(ctx)
		if n, err := e.Where(builder.Eq{"owner_id": rw.OwnerID}).Count(new(RequiredWorkflow)); err != nil {
			return err
		} else if n >= MaxRequiredWorkflows {
			return util.NewInvalidArgumentErrorf("at most %d required workflows", MaxRequiredWorkflows)
		}
		if has, err := e.Where(builder.Eq{"owner_id": rw.OwnerID, "name": rw.Name}).Exist(new(RequiredWorkflow)); err != nil {
			return err
		} else if has {
			return util.NewAlreadyExistErrorf("a required workflow named %q already exists", rw.Name)
		}
		if _, err := e.Insert(rw); err != nil {
			return err
		}
		return recordRequiredWorkflow(ctx, audit_model.LevelActions{Org: "org.actions_required_workflow.created"}, rw)
	})
	if err != nil && !errors.Is(err, util.ErrInvalidArgument) && !errors.Is(err, util.ErrAlreadyExist) {
		// a concurrent insert of the same name loses on the unique key
		if has, _ := db.GetEngine(ctx).Where(builder.Eq{"owner_id": rw.OwnerID, "name": rw.Name}).Exist(new(RequiredWorkflow)); has {
			return util.NewAlreadyExistErrorf("a required workflow named %q already exists", rw.Name)
		}
	}
	return err
}

// DeleteRequiredWorkflow deletes the required workflow id of ownerID.
func DeleteRequiredWorkflow(ctx context.Context, ownerID, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		rw, err := GetRequiredWorkflow(ctx, ownerID, id)
		if err != nil {
			return err
		}
		if n, err := db.GetEngine(ctx).Where(builder.Eq{"id": id, "owner_id": ownerID}).Delete(new(RequiredWorkflow)); err != nil {
			return err
		} else if n == 0 {
			return util.NewNotExistErrorf("required workflow does not exist")
		}
		return recordRequiredWorkflow(ctx, audit_model.LevelActions{Org: "org.actions_required_workflow.deleted"}, rw)
	})
}

// GetLatestRequiredWorkflowRun returns the latest run of the required workflow rwID for the pull request prID at its
// head commit sha, with the file read at sourceCommit, made for the base branch base and not before since (the last
// change of the base branch), nil if there is none: a run of another pull request with the same head, of an older
// version of the file, or from when the pull request had another base, doesn't count.
func GetLatestRequiredWorkflowRun(ctx context.Context, prID, rwID int64, sha, sourceCommit, base string, since timeutil.TimeStamp) (*ActionRun, error) {
	run := &ActionRun{}
	has, err := db.GetEngine(ctx).Where(builder.Eq{
		"pull_request_id": prID, "required_workflow_id": rwID, "commit_sha": sha, "workflow_source_commit": sourceCommit,
		"required_workflow_base_branch": base,
	}).And(builder.Gte{"created": since}).Desc("id").Get(run)
	if err != nil {
		return nil, fmt.Errorf("GetLatestRequiredWorkflowRun: %w", err)
	} else if !has {
		return nil, nil //nolint:nilnil // no run yet: the check is pending
	}
	return run, nil
}

// RenameRequiredWorkflowRunBase makes the required runs for pull requests into the branch from of the repository
// follow its rename to to, as the pull requests themselves do.
func RenameRequiredWorkflowRunBase(ctx context.Context, repoID int64, from, to string) error {
	// by table: an update of the bean would also match and bump the runs' version
	_, err := db.GetEngine(ctx).Table("action_run").Where(builder.Eq{"repo_id": repoID, "required_workflow_base_branch": from}.And(builder.Neq{"required_workflow_id": 0})).
		Update(map[string]any{"required_workflow_base_branch": to})
	return err
}
