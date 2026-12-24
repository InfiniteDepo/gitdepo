// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
)

// Git pod states of a project share (docs/git-pods.md).
const (
	// GitPodReady: the controller made the share's Git pods, so git over HTTP goes to them.
	GitPodReady = "ready"
	// GitPodNoVolume: the share's PVC isn't bound (no PersistentVolume of its name), so it has no Git pods and git
	// runs on the main instances' own mount of the share.
	GitPodNoVolume = "no_volume"
)

// GitPodShare is the state the Git pod controller last found for a project share; a share without a row has no
// Git pods.
type GitPodShare struct {
	Share string             `xorm:"pk VARCHAR(64)"`
	State string             `xorm:"VARCHAR(16) NOT NULL"`
	Since timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"` // when it got this state
}

func init() {
	db.RegisterModel(new(GitPodShare))
}

// HasGitPod reports whether git for the share goes to its Git pods.
func HasGitPod(ctx context.Context, share string) (bool, error) {
	return db.GetEngine(ctx).Where("share = ? AND state = ?", share, GitPodReady).Exist(new(GitPodShare))
}

// FindGitPodShares returns every share's row, by share.
func FindGitPodShares(ctx context.Context) ([]*GitPodShare, error) {
	var rows []*GitPodShare
	return rows, db.GetEngine(ctx).OrderBy("share").Find(&rows)
}

// SetGitPodShares stores the state of every share and removes the rows of other shares; it returns the shares whose
// state changed (new ones included).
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
			if ok && prev == state {
				continue
			}
			row := &GitPodShare{Share: share, State: state, Since: timeutil.TimeStampNow()}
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
