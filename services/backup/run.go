// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	audit_model "forgejo.org/models/audit"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/repobundle"

	"xorm.io/builder"
)

var (
	// ErrRunning is returned for a policy that is running: a policy runs once at a time, on one instance.
	ErrRunning = errors.New("a run of this backup policy is in progress")
	// ErrInterrupted is returned with a run that stopped because its context ended (shutdown, lost lock).
	ErrInterrupted = errors.New("the backup run was interrupted")
)

// deleteObjectRow is a variable for tests.
var deleteObjectRow = backup_model.DeleteUnneededObject

// DefaultKeepRuns is the number of completed runs a policy keeps unless it says otherwise.
const DefaultKeepRuns = 30

// What started a run.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
)

// maxRunErrors is the most repository errors a run keeps.
const maxRunErrors = 100

// CatalogFormat is the version of the catalog's format.
const CatalogFormat = 1

// Catalog is what a run wrote, uploaded to <prefix>/p<policy id>/catalog/runs/<id>.json in the account's default
// (online) tier: what a restore of one repository needs without reading anything else from the target. Keys are
// below <prefix>/p<policy id>.
type Catalog struct {
	Format int           `json:"format"`
	Policy CatalogPolicy `json:"policy"`
	Run    CatalogRun    `json:"run"`
	Repos  []CatalogRepo `json:"repos"`
}

type CatalogPolicy struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type CatalogRun struct {
	ID       int64     `json:"id"`
	Status   string    `json:"status"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
}

// CatalogRepo is a repository at the point the run backed it up at: the bundles of its chain up to that point, to
// apply in order, and the branch and tag tips to set. Failed marks one this run could not back up, at the point of
// an earlier run (none if no run had one).
type CatalogRepo struct {
	RepoID        int64             `json:"repo_id"`
	Name          string            `json:"name"`
	Failed        bool              `json:"failed,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	ObjectFormat  string            `json:"object_format,omitempty"`
	DefaultBranch string            `json:"default_branch,omitempty"`
	ChainID       int64             `json:"chain_id,omitempty"`
	BundleID      int64             `json:"bundle_id,omitempty"`
	Refs          map[string]string `json:"refs,omitempty"`
	Objects       []CatalogObject   `json:"objects,omitempty"`
}

type CatalogObject struct {
	Key      string `json:"key"`
	BundleID int64  `json:"bundle_id"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Tier     string `json:"tier,omitempty"`
}

// OpenProfile opens the storage of a profile.
var OpenProfile = func(name string) (storage.TieredStorage, error) {
	cfg := setting.BackupProfiles[name]
	if cfg == nil {
		return nil, fmt.Errorf("no backup profile %q", name)
	}
	return storage.NewTieredStorage(cfg)
}

type runner struct {
	policy  *backup_model.Policy
	run     *backup_model.Run
	store   storage.TieredStorage
	tmp     string
	failed  map[int64]bool // repositories this run could not back up
	last    map[int64]*backup_model.RunRepo
	catalog Catalog
}

// Run runs a policy now, unless it is running (ErrRunning). The run is recorded whatever its result; the error is
// only for what kept the run from being recorded.
func Run(ctx context.Context, policyID int64, trigger string) (*backup_model.Run, error) {
	ok, held, release, err := globallock.TryLock(ctx, lockKey(policyID))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrRunning
	}
	defer release()
	ctx = held
	p, err := backup_model.GetPolicyByID(ctx, policyID)
	if err != nil {
		return nil, err
	}
	now := timeutil.TimeStampNow()
	if err := backup_model.InterruptRuns(ctx, p.ID, now); err != nil {
		return nil, err
	}
	r := &runner{policy: p, failed: map[int64]bool{}, run: &backup_model.Run{PolicyID: p.ID, TriggeredBy: trigger, Status: backup_model.RunRunning, StartedUnix: now}}
	if err := backup_model.InsertRun(ctx, r.run); err != nil {
		return nil, err
	}
	reason, err := r.do(ctx)
	interrupted := ctx.Err() != nil
	if interrupted {
		reason = "interrupted"
	}
	if err != nil && !interrupted {
		log.Error("Backup policy %s, run %d: %v", p.Name, r.run.ID, err)
	}
	if reason != "" {
		r.run.Status = backup_model.RunFailed
		r.run.Errors = append([]backup_model.RunError{{Reason: reason}}, r.run.Errors...)
	}
	r.run.FinishedUnix = timeutil.TimeStampNow()
	// an interrupted run is still recorded as such
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := backup_model.UpdateRun(ctx, r.run); err != nil {
		return nil, err
	}
	pruned := map[string]any{}
	if r.store != nil && r.run.Done() && !interrupted {
		if pruned, err = r.prune(ctx, held); err != nil {
			log.Error("Backup policy %s: retention: %v", p.Name, err) // the next run tries again
		}
	}
	reasons := make([]string, 0, len(r.run.Errors))
	for _, e := range r.run.Errors {
		reasons = append(reasons, e.Reason)
	}
	slices.Sort(reasons)
	result := audit_model.ResultSuccess
	if r.run.Status == backup_model.RunFailed {
		result = audit_model.ResultFailure
	}
	audit_model.RecordActivity(ctx, audit_model.Event{
		Action: "admin.backup_policy.run_finished", Result: result, TargetType: "backup_policy", TargetID: p.ID, TargetName: p.Name,
		Data: map[string]any{
			"run_id": r.run.ID, "status": r.run.Status, "trigger": trigger, "bytes": r.run.BytesUploaded, "reasons": slices.Compact(reasons),
			"counts": map[string]any{"repos_ok": r.run.ReposOK, "repos_failed": r.run.ReposFailed, "objects": r.run.ObjectsSent}, "pruned": pruned,
		},
	})
	if interrupted {
		return r.run, ErrInterrupted
	}
	return r.run, nil
}

// do backs up every repository in scope and uploads the catalog. It returns the reason code of a failed run.
func (r *runner) do(ctx context.Context) (string, error) {
	if !setting.Backups.Enabled {
		return "disabled", nil
	}
	var err error
	if r.store, err = OpenProfile(r.policy.Profile); err != nil {
		return "profile", err
	}
	if r.last, err = backup_model.GetLastRunRepos(ctx, r.policy.ID); err != nil {
		return "internal", err
	}
	if r.tmp, err = repo_module.CreateTemporaryPath("backup-run"); err != nil {
		return "internal", err
	}
	defer func() {
		if err := repo_module.RemoveTemporaryPath(r.tmp); err != nil {
			log.Error("RemoveTemporaryPath: %v", err)
		}
	}()
	r.catalog = Catalog{
		Format: CatalogFormat, Policy: CatalogPolicy{ID: r.policy.ID, Name: r.policy.Name},
		Run: CatalogRun{ID: r.run.ID, Started: r.run.StartedUnix.AsTime().UTC()},
	}
	if err := db.Iterate(ctx, scopeCond(r.policy), func(ctx context.Context, repo *repo_model.Repository) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return r.repo(ctx, repo)
	}); err != nil {
		return "internal", err
	}
	switch {
	case r.run.ReposFailed == 0:
		r.run.Status = backup_model.RunSucceeded
	case r.run.ReposOK > 0:
		r.run.Status = backup_model.RunPartial
	default:
		r.run.Status = backup_model.RunFailed
	}
	r.catalog.Run.Status, r.catalog.Run.Finished = r.run.Status, time.Now().UTC()
	data, err := json.Marshal(r.catalog)
	if err != nil {
		return "internal", err
	}
	key := fmt.Sprintf("catalog/runs/%d.json", r.run.ID)
	if _, err := r.store.SaveTier(r.key(key), bytes.NewReader(data), int64(len(data)), ""); err != nil {
		return "catalog", err
	}
	r.run.Catalog = key
	r.run.BytesUploaded += int64(len(data))
	return "", nil
}

// scopeCond selects the repositories of a policy that have a bundle to back up.
func scopeCond(p *backup_model.Policy) builder.Cond {
	scope := builder.NewCond()
	if len(p.RepoIDs) > 0 {
		scope = scope.Or(builder.In("id", p.RepoIDs))
	}
	if len(p.OrgIDs) > 0 {
		scope = scope.Or(builder.In("owner_id", p.OrgIDs))
	}
	if !scope.IsValid() {
		return builder.Expr("1 = 0")
	}
	return builder.And(scope, builder.Eq{"is_empty": false, "status": repo_model.RepositoryReady})
}

// key is where an object of the policy is in its target: below the prefix, in a folder of the policy's own, so two
// policies never share (or prune) an object.
func (r *runner) key(key string) string {
	return path.Join(r.policy.Prefix, fmt.Sprintf("p%d", r.policy.ID), key)
}

// repo backs up one repository: its bundle chain made current, then the bundles the target doesn't have yet.
func (r *runner) repo(ctx context.Context, repo *repo_model.Repository) error {
	b, err := repobundle.Export(ctx, repo)
	if errors.Is(err, repobundle.ErrNotDue) || errors.Is(err, repobundle.ErrBusy) {
		// the last bundle is the current point (or, while the repository is moved, the latest one there is)
		b, err = repo_model.GetLatestRepoBundle(ctx, repo.ID)
	} else if err != nil {
		log.Error("Backup policy %s: bundle of repository %d: %v", r.policy.Name, repo.ID, err)
		return r.fail(ctx, repo, "bundle")
	}
	if err != nil {
		return err
	}
	if b == nil {
		return r.fail(ctx, repo, "no_bundle")
	}
	chain, err := repo_model.GetRepoBundleChain(ctx, b)
	if err != nil {
		return err
	}
	// the chain is claimed before its objects are looked for: from here on no retention deletes one this run found
	// in the target (DeleteUnneededObject)
	rr := &backup_model.RunRepo{RunID: r.run.ID, PolicyID: r.policy.ID, RepoID: repo.ID, RepoName: repo.FullName(), ChainID: b.ChainID()}
	if err := backup_model.InsertRunRepo(ctx, rr); err != nil {
		return err
	}
	for _, c := range chain {
		if c.Path == "" {
			continue // only refs: nothing to upload
		}
		if has, err := backup_model.HasObject(ctx, r.policy.ID, c.ID); err != nil {
			return err
		} else if has {
			continue
		}
		if reason, err := r.upload(ctx, c); reason != "" {
			log.Error("Backup policy %s: bundle %d of repository %d: %s: %v", r.policy.Name, c.ID, repo.ID, reason, err)
			if err := backup_model.DeleteRunRepo(ctx, rr.ID); err != nil {
				return err
			}
			return r.fail(ctx, repo, reason)
		} else if err != nil {
			return err
		}
	}
	rr.BundleID, rr.ObjectFormat, rr.DefaultBranch, rr.Refs = b.ID, b.ObjectFormat, b.DefaultBranch, b.Refs
	if err := backup_model.UpdateRunRepo(ctx, rr); err != nil {
		return err
	}
	r.run.ReposOK++
	return r.addToCatalog(ctx, rr, "")
}

// upload writes one bundle to the target and records it; reason is set when the bundle could not be written.
func (r *runner) upload(ctx context.Context, b *repo_model.RepoBundle) (reason string, err error) {
	file := filepath.Join(r.tmp, fmt.Sprintf("%d.bundle", b.ID))
	defer os.Remove(file)
	if err := repobundle.Download(b, file); err != nil {
		return "source", err // checked against its checksum: a damaged file is never sent
	}
	f, err := os.Open(file)
	if err != nil {
		return "source", err
	}
	defer f.Close()
	kind := "inc"
	if b.IsFull() {
		kind = "full"
	}
	key := fmt.Sprintf("repos/%d/chain-%d/%s-%d.bundle", b.RepoID, b.ChainID(), kind, b.ID)
	h := sha256.New()
	n, err := r.store.SaveTier(r.key(key), io.TeeReader(f, h), b.Size, r.policy.Tier)
	if err != nil {
		return "upload", err
	}
	if n == b.Size && hex.EncodeToString(h.Sum(nil)) == b.SHA256 {
		// what the target stored, not only what was sent
		if info, err := r.store.Stat(r.key(key)); err != nil {
			return "upload", err
		} else if info.Size() != b.Size {
			n = -1
		}
	}
	if n != b.Size || hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
		if err := r.store.Delete(r.key(key)); err != nil {
			log.Error("Backup policy %s: delete the damaged upload %s: %v", r.policy.Name, key, err)
		}
		return "checksum", errors.New("the stored object differs from the bundle")
	}
	r.run.ObjectsSent++
	r.run.BytesUploaded += n
	// the object is in the target: record it also when the run is being interrupted, or no run would know of it and
	// retention would never delete it
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return "", backup_model.InsertObject(ctx, &backup_model.Object{
		PolicyID: r.policy.ID, RepoID: b.RepoID, RunID: r.run.ID, ChainID: b.ChainID(), BundleID: b.ID, ObjectKey: key,
		Checksum: b.SHA256, Size: b.Size, Tier: r.policy.Tier, CreatedUnix: timeutil.TimeStampNow(),
	})
}

// fail records a repository this run could not back up. It keeps the point of the last run that had one, so the
// chain it needs stays and the catalog still restores it.
func (r *runner) fail(ctx context.Context, repo *repo_model.Repository, reason string) error {
	r.run.ReposFailed++
	r.failed[repo.ID] = true
	if len(r.run.Errors) < maxRunErrors {
		r.run.Errors = append(r.run.Errors, backup_model.RunError{RepoID: repo.ID, Reason: reason})
	}
	last := r.last[repo.ID]
	if last == nil {
		r.catalog.Repos = append(r.catalog.Repos, CatalogRepo{RepoID: repo.ID, Name: repo.FullName(), Failed: true, Reason: reason})
		return nil
	}
	rr := *last
	rr.ID, rr.RunID, rr.Failed = 0, r.run.ID, true
	if err := backup_model.InsertRunRepo(ctx, &rr); err != nil {
		return err
	}
	return r.addToCatalog(ctx, &rr, reason)
}

func (r *runner) addToCatalog(ctx context.Context, rr *backup_model.RunRepo, reason string) error {
	objects, err := backup_model.FindChainObjects(ctx, r.policy.ID, rr.ChainID, rr.BundleID)
	if err != nil {
		return err
	}
	entry := CatalogRepo{
		RepoID: rr.RepoID, Name: rr.RepoName, Failed: rr.Failed, Reason: reason, ObjectFormat: rr.ObjectFormat,
		DefaultBranch: rr.DefaultBranch, ChainID: rr.ChainID, BundleID: rr.BundleID, Refs: rr.Refs,
	}
	for _, o := range objects {
		entry.Objects = append(entry.Objects, CatalogObject{Key: o.ObjectKey, BundleID: o.BundleID, SHA256: o.Checksum, Size: o.Size, Tier: o.Tier})
	}
	r.catalog.Repos = append(r.catalog.Repos, entry)
	return nil
}

// prune applies the policy's retention: the runs it doesn't keep lose their catalog and rows, then the chains no
// kept run needs are deleted from the target. KeepRuns counts completed runs only (failed ones are kept by age), and
// the newest completed run is always kept, so what this run uploaded for the repositories it backed up is needed. The
// objects of repositories it could not back up stay too: the next run of such a repository needs them, and a tier
// like Archive charges for an early deletion.
//
// held is the context of the policy's lock. Once it has ended, whatever ended it (the lock was lost, or the
// instance is stopping and no longer renews it), another instance can be running the policy, so no further deletion
// is started (the next run prunes). A deletion can still be under way then, and a paused instance notices nothing,
// so an object is deleted in two steps that hold without the lock: its row first, in a statement that refuses while
// a run needs or claims its chain (a run claims a chain before it looks for its objects), then the object itself,
// only if the row was removed. A failure between the two leaves an object without a row in the target, never a row
// without its object.
func (r *runner) prune(ctx, held context.Context) (map[string]any, error) {
	p := r.policy
	pruned := map[string]any{"runs": 0, "objects": 0}
	lost := func() bool {
		if held.Err() == nil {
			return false
		}
		log.Warn("Backup policy %s, run %d: the run no longer holds the lock (%v), the next run applies the retention", p.Name, r.run.ID, context.Cause(held))
		return true
	}
	if lost() {
		return pruned, nil
	}
	runs, err := backup_model.FindRuns(ctx, p.ID, 0)
	if err != nil {
		return nil, err
	}
	cutoff := timeutil.TimeStampNow().AddDuration(-time.Duration(p.KeepDays) * 24 * time.Hour)
	done, prunedRuns, prunedObjects := 0, 0, 0
	defer func() { pruned["runs"], pruned["objects"] = prunedRuns, prunedObjects }()
	for _, run := range runs {
		keep := run.Status == backup_model.RunRunning || p.KeepDays > 0 && run.StartedUnix >= cutoff
		if run.Done() {
			done++
			keep = keep || done == 1 || done <= p.KeepRuns
		}
		if keep {
			continue
		}
		if lost() {
			return pruned, nil
		}
		if run.Catalog != "" {
			if err := r.store.Delete(r.key(run.Catalog)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		if err := backup_model.DeleteRun(ctx, run.ID); err != nil {
			return nil, err
		}
		prunedRuns++
	}
	objects, err := backup_model.FindUnneededObjects(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, o := range objects {
		if r.failed[o.RepoID] || o.RunID > r.run.ID {
			continue
		}
		if lost() {
			return pruned, nil
		}
		if deleted, err := deleteObjectRow(ctx, o.ID); err != nil {
			return nil, err
		} else if !deleted {
			continue // a run needs the chain again
		}
		if err := r.store.Delete(r.key(o.ObjectKey)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		prunedObjects++
	}
	return pruned, nil
}
