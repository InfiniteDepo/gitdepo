// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"
	"strconv"
	"strings"
	"time"

	"forgejo.org/models/db"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// Git pod states of a project share (docs/git-pods.md).
const (
	// GitPodReady: the controller made the share's Git pods, so git over HTTP goes to them.
	GitPodReady = "ready"
	// GitPodNoVolume: the share's PVC isn't bound (no PersistentVolume of its name), so it has no Git pods and git
	// runs on the main instances' own mount of the share.
	GitPodNoVolume = "no_volume"
	// GitPodScaledToZero: the share's Git pods were idle and scaled to zero replicas; the next git request wakes them.
	GitPodScaledToZero = "scaled_to_zero"
	// GitPodWaking: a git request scaled the share's Git pods back up and waits for them to be ready.
	GitPodWaking = "waking"
	// GitPodVolumeKept: the share's kind is no longer in [git_pods] SHARE_KINDS, but it still holds data, so the
	// controller keeps its PVC (and pv-manifests its PersistentVolume); it has no Git pods.
	GitPodVolumeKept = "volume_kept"
)

// GitPodHasPods reports whether a share in state has Git pods (running or scaled to zero), so git goes to them.
func GitPodHasPods(state string) bool {
	return state == GitPodReady || state == GitPodScaledToZero || state == GitPodWaking
}

// GitPodShare is the state the Git pod controller last found for a project share; a share without a row has no
// Git pods. The controller writes the rows; the main instances only touch LastActivity and wake a share.
type GitPodShare struct {
	Share        string             `xorm:"pk VARCHAR(64)"`
	State        string             `xorm:"VARCHAR(16) NOT NULL"`
	Since        timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"` // when it got this state
	LastActivity timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"` // the last git request, written at most about once a minute
}

func init() {
	db.RegisterModel(new(GitPodShare))
}

// GetGitPodShare returns the share's row, nil without one.
func GetGitPodShare(ctx context.Context, share string) (*GitPodShare, error) {
	row := new(GitPodShare)
	if has, err := db.GetEngine(ctx).ID(share).Get(row); err != nil || !has {
		return nil, err
	}
	return row, nil
}

// FindGitPodShares returns every share's row, by share.
func FindGitPodShares(ctx context.Context) ([]*GitPodShare, error) {
	var rows []*GitPodShare
	return rows, db.GetEngine(ctx).OrderBy("share").Find(&rows)
}

// TouchGitPodShare records git activity on the share now. It is one UPDATE of the row, so it is ordered against
// SetGitPodIdle: a request that touched first is never scaled down under it.
func TouchGitPodShare(ctx context.Context, share string) error {
	now := timeutil.TimeStampNow()
	_, err := db.GetEngine(ctx).Exec("UPDATE git_pod_share SET last_activity = ? WHERE share = ? AND last_activity < ?", now, share, now)
	return err
}

// SetGitPodActivityKnown sets an unknown (0) last activity of the share to now, and reports whether it did: the
// controller never scales a share down whose activity it doesn't know.
func SetGitPodActivityKnown(ctx context.Context, share string) (bool, error) {
	n, err := db.GetEngine(ctx).Exec("UPDATE git_pod_share SET last_activity = ? WHERE share = ? AND last_activity = 0", timeutil.TimeStampNow(), share)
	if err != nil {
		return false, err
	}
	rows, err := n.RowsAffected()
	return rows > 0, err
}

// HasActiveRepoMoveOnShare reports whether a move copies from or to the share.
func HasActiveRepoMoveOnShare(ctx context.Context, share string) (bool, error) {
	return db.GetEngine(ctx).Where(builder.Gt{"active": 0}.And(builder.Eq{"source_share": share}.Or(builder.Eq{"target_share": share}))).
		Exist(new(RepoMove))
}

// SetGitPodState moves the share from one of the states from to state to, and reports whether it did.
func SetGitPodState(ctx context.Context, share, to string, from ...string) (bool, error) {
	n, err := db.GetEngine(ctx).Where(builder.Eq{"share": share}.And(builder.In("state", from))).Cols("state", "since").
		Update(&GitPodShare{State: to, Since: timeutil.TimeStampNow()})
	return n > 0, err
}

// RestoreGitPodState puts back the state and since of a share that SetGitPodState moved to GitPodWaking.
func RestoreGitPodState(ctx context.Context, share, state string, since timeutil.TimeStamp) error {
	_, err := db.GetEngine(ctx).Where(builder.Eq{"share": share, "state": GitPodWaking}).Cols("state", "since").
		Update(&GitPodShare{State: state, Since: since})
	return err
}

// SetGitPodIdle moves the share to GitPodScaledToZero if it has run (ready or waking) with no git activity since
// before cutoff (an unknown, 0, activity is never idle), and reports whether it did.
func SetGitPodIdle(ctx context.Context, share string, cutoff timeutil.TimeStamp) (bool, error) {
	n, err := db.GetEngine(ctx).Where(builder.Eq{"share": share}.And(builder.In("state", GitPodReady, GitPodWaking)).
		And(builder.Gt{"last_activity": 0}).And(builder.Lt{"last_activity": cutoff}).And(builder.Lt{"since": cutoff})).Cols("state", "since").
		Update(&GitPodShare{State: GitPodScaledToZero, Since: timeutil.TimeStampNow()})
	return n > 0, err
}

// SetGitPodShares stores the state of every share and removes the rows of other shares; it returns the shares whose
// state changed (new ones included). GitPodReady means "has Git pods": a share that is scaled to zero or waking
// keeps that state, which only SetGitPodState and SetGitPodIdle change.
func SetGitPodShares(ctx context.Context, states map[string]string) (changed []string, err error) {
	return changed, db.WithTx(ctx, func(ctx context.Context) error {
		rows, err := FindGitPodShares(ctx)
		if err != nil {
			return err
		}
		old := make(map[string]string, len(rows))
		for _, r := range rows {
			old[r.Share] = r.State
			if _, ok := states[r.Share]; !ok {
				if _, err := db.GetEngine(ctx).Where("share = ?", r.Share).Delete(new(GitPodShare)); err != nil {
					return err
				}
			}
		}
		for share, state := range states {
			prev, ok := old[share]
			if ok && (prev == state || state == GitPodReady && GitPodHasPods(prev)) {
				continue
			}
			now := timeutil.TimeStampNow()
			row := &GitPodShare{Share: share, State: state, Since: now, LastActivity: now}
			if ok {
				_, err = db.GetEngine(ctx).ID(share).Cols("state", "since").Update(row)
			} else {
				_, err = db.GetEngine(ctx).Insert(row)
			}
			if err != nil {
				return err
			}
			changed = append(changed, share)
		}
		return nil
	})
}

// ShareProjectID is the project of a project share (p-<id> or p-<id>-o<org>), 0 for any other share.
func ShareProjectID(share string) int64 {
	rest, ok := strings.CutPrefix(share, "p-")
	if !ok {
		return 0
	}
	rest, _, _ = strings.Cut(rest, "-")
	id, _ := strconv.ParseInt(rest, 10, 64)
	return id
}

// ShareOwnerID is the owner of an organization's direct share (o-<id>-direct) or a personal share (u-<id>), 0 for
// any other share.
func ShareOwnerID(share string) int64 {
	rest, ok := strings.CutPrefix(share, "u-")
	if !ok {
		if rest, ok = strings.CutPrefix(share, "o-"); !ok {
			return 0
		}
		if rest, ok = strings.CutSuffix(rest, "-direct"); !ok {
			return 0
		}
	}
	id, _ := strconv.ParseInt(rest, 10, 64)
	return id
}

// GitPodProjects returns the projects with Git pod settings of their own (pinned or an idle time), by ID, with only
// those settings loaded.
func GitPodProjects(ctx context.Context) (map[int64]*RepoGroup, error) {
	projects := map[int64]*RepoGroup{}
	return projects, db.GetEngine(ctx).Where(builder.Eq{"git_pod_warm": true}.Or(builder.Neq{"git_pod_idle_timeout": 0})).
		Cols("id", "git_pod_warm", "git_pod_idle_timeout").Find(&projects)
}

// SetRepoGroupGitPodWarm keeps (or no longer keeps) the Git pods of the project's shares running when idle, and
// records it; an unchanged flag records nothing.
func SetRepoGroupGitPodWarm(ctx context.Context, group *RepoGroup, warm bool) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		n, err := db.GetEngine(ctx).ID(group.ID).Where(builder.Neq{"git_pod_warm": warm}).Cols("git_pod_warm").NoAutoTime().
			Update(&RepoGroup{GitPodWarm: warm})
		if err != nil || n == 0 {
			return err
		}
		group.GitPodWarm = warm
		action := "admin.git_pod.unpinned"
		if warm {
			action = "admin.git_pod.pinned"
		}
		return RecordProject(ctx, action, group, map[string]any{"name": group.Name, "share": group.StorageShare()})
	})
}

// SetRepoGroupGitPodIdleTimeout sets how long the project's shares may go without git traffic before their Git pods
// are scaled to zero (0: the site's IDLE_TIMEOUT; else at least setting.GitPodMinIdleTimeout), and records it; an
// unchanged value records nothing.
func SetRepoGroupGitPodIdleTimeout(ctx context.Context, group *RepoGroup, idle time.Duration) error {
	if idle != 0 && idle < setting.GitPodMinIdleTimeout {
		return util.NewInvalidArgumentErrorf("idle time below %s", setting.GitPodMinIdleTimeout)
	}
	secs := int64(idle / time.Second)
	return db.WithTx(ctx, func(ctx context.Context) error {
		var before int64
		if _, err := db.GetEngine(ctx).Table("repo_group").Where(builder.Eq{"id": group.ID}).Cols("git_pod_idle_timeout").Get(&before); err != nil {
			return err
		}
		n, err := db.GetEngine(ctx).ID(group.ID).Where(builder.Neq{"git_pod_idle_timeout": secs}).Cols("git_pod_idle_timeout").NoAutoTime().
			Update(&RepoGroup{GitPodIdleTimeout: secs})
		if err != nil || n == 0 {
			return err
		}
		group.GitPodIdleTimeout = secs
		return RecordProject(ctx, "admin.git_pod.idle_timeout_changed", group, map[string]any{
			"name": group.Name, "share": group.StorageShare(),
			"before": map[string]any{"idle_timeout": before}, "after": map[string]any{"idle_timeout": secs},
		})
	})
}
