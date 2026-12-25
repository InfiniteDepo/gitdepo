// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
)

// Kube is this instance's client of the API server, set by Init: every instance runs with the controller's service
// account, so a git request can wake its share's Git pods without waiting for the leader. Tests replace it.
var Kube Client

// scaleLock serializes every change of a share's replicas and Git pod state: a wake against the controller's idle
// scale-down and repairs, across instances.
func scaleLock(share string) string {
	return "git_pod_scale_" + share
}

var (
	// touchEvery is how often git activity on a share is written, per instance.
	touchEvery = time.Minute
	// wakePoll is how often a wake asks whether the share's pods are ready.
	wakePoll = 500 * time.Millisecond
)

// activity counts this instance's git requests in flight per share and when it last wrote each share's activity.
var activity = struct {
	sync.Mutex
	inFlight map[string]int
	written  map[string]time.Time
}{inFlight: map[string]int{}, written: map[string]time.Time{}}

// touch writes the share's activity unless this instance did within touchEvery.
func touch(ctx context.Context, share string) {
	activity.Lock()
	t := now()
	due := t.Sub(activity.written[share]) >= touchEvery
	if due {
		activity.written[share] = t
	}
	activity.Unlock()
	if !due {
		return
	}
	if err := repo_model.TouchGitPodShare(ctx, share); err != nil {
		log.Error("Git pods: record activity of %s: %v", share, err)
		activity.Lock()
		delete(activity.written, share) // the next request tries again
		activity.Unlock()
	}
}

// touchInFlight keeps the activity of shares with git requests in flight in this instance recent, so a long clone or
// push is never scaled down under it: every share's last activity is at most about touchEvery old while it has one.
func touchInFlight(ctx context.Context) {
	t := time.NewTicker(touchEvery / 2)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		activity.Lock()
		shares := make([]string, 0, len(activity.inFlight))
		for share := range activity.inFlight {
			shares = append(shares, share)
		}
		activity.Unlock()
		for _, share := range shares {
			touch(ctx, share)
		}
	}
}

// Use routes a git request for a repository on a project share. It records the request's activity first, so the
// controller can't scale the share down under it, then reports whether git runs in the share's Git pods: once the
// controller made them, after waking them when they were scaled to zero (Use waits up to [git_pods] WAKE_TIMEOUT
// and never reads the request). Without Git pods (none yet, no volume, the state can't be read) git runs on the main
// instances' own mount. A wake that fails or times out wraps gitpod.ErrUnavailable. done ends the request.
func Use(ctx context.Context, share string) (inPod bool, done func(), err error) {
	activity.Lock()
	activity.inFlight[share]++
	activity.Unlock()
	done = sync.OnceFunc(func() {
		activity.Lock()
		if activity.inFlight[share]--; activity.inFlight[share] <= 0 {
			delete(activity.inFlight, share)
		}
		activity.Unlock()
	})
	touch(ctx, share)
	row, err := repo_model.GetGitPodShare(ctx, share)
	if err != nil {
		log.Error("Git pod state of %s: %v", share, err)
		return false, done, nil
	}
	if row == nil || !repo_model.GitPodHasPods(row.State) {
		return false, done, nil
	}
	if row.State == repo_model.GitPodReady {
		return true, done, nil
	}
	if err := wake(ctx, share); err != nil {
		if errors.Is(err, errNoPods) {
			return false, done, nil
		}
		return true, done, err
	}
	return true, done, nil
}

// errNoPods is a share that lost its Git pods while a request woke it.
var errNoPods = errors.New("the share has no Git pods")

type wakeCall struct {
	done chan struct{}
	err  error
}

// wakes are the wakes running in this instance: concurrent requests for a share share one.
var wakes = struct {
	sync.Mutex
	calls map[string]*wakeCall
}{calls: map[string]*wakeCall{}}

// wake scales the share's Git pods back up and waits for them to be ready, at most WAKE_TIMEOUT, or until ctx ends.
func wake(ctx context.Context, share string) error {
	wakes.Lock()
	call := wakes.calls[share]
	if call == nil {
		call = &wakeCall{done: make(chan struct{})}
		wakes.calls[share] = call
		// the wake doesn't belong to the first request: the others wait for it too
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setting.GitPods.WakeTimeout)
		go func() {
			defer cancel()
			call.err = doWake(wctx, share)
			wakes.Lock()
			delete(wakes.calls, share)
			wakes.Unlock()
			close(call.done)
		}()
	}
	wakes.Unlock()
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func doWake(ctx context.Context, share string) error {
	if err := scaleUp(ctx, share); err != nil {
		return err
	}
	for !gitpod.Healthy(ctx, share) {
		select {
		case <-ctx.Done():
			log.Warn("Git pods: %s not ready within %s", share, setting.GitPods.WakeTimeout)
			return fmt.Errorf("%w: not ready within %s", gitpod.ErrUnavailable, setting.GitPods.WakeTimeout)
		case <-time.After(wakePoll):
		}
	}
	if _, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodWaking); err != nil {
		log.Error("Git pods: record %s ready: %v", share, err)
	}
	return nil
}

// scaleUp moves a share that is scaled to zero to waking and scales its Deployment to one pod; a share already
// waking is scaled again, in case the instance that woke it stopped before it could.
func scaleUp(ctx context.Context, share string) error {
	held, release, err := globallock.Lock(ctx, scaleLock(share))
	if err != nil {
		return fmt.Errorf("%w: %v", gitpod.ErrUnavailable, err)
	}
	defer release()
	row, err := repo_model.GetGitPodShare(held, share)
	switch {
	case err != nil:
		return err
	case row == nil || !repo_model.GitPodHasPods(row.State):
		return errNoPods
	case row.State == repo_model.GitPodReady:
		return nil
	case row.State == repo_model.GitPodScaledToZero:
		if _, err := repo_model.SetGitPodState(held, share, repo_model.GitPodWaking, repo_model.GitPodScaledToZero); err != nil {
			return err
		}
		log.Info("Git pods: wake %s", share)
	}
	if Kube == nil {
		return fmt.Errorf("%w: no Kubernetes client", gitpod.ErrUnavailable)
	}
	if err := Kube.Scale(held, gitpod.ServiceName(share), 1); err != nil {
		return fmt.Errorf("%w: %v", gitpod.ErrUnavailable, err)
	}
	return nil
}

// scaleShare decides the replicas of one share with Git pods, under its scale lock, from its state as stored now:
// it scales an idle share to zero (never a pinned one or one a move is on; requests in flight keep their share's
// activity recent), wakes a pinned one, repairs replicas that differ from the state, records a waking share whose
// pods are ready, and applies the share's HorizontalPodAutoscaler and PodDisruptionBudget. It returns whether the
// share keeps them. stored is the share's Deployment as last applied.
func scaleShare(ctx context.Context, c Client, share string, stored Object, warm, moving bool) (hpaKept, pdbKept bool, err error) {
	held, release, err := globallock.Lock(ctx, scaleLock(share))
	if err != nil {
		return false, false, err
	}
	defer release()
	row, err := repo_model.GetGitPodShare(held, share)
	if err != nil || row == nil || !repo_model.GitPodHasPods(row.State) {
		return false, false, err
	}
	name := gitpod.ServiceName(share)
	spec, _ := stored["spec"].(map[string]any)
	status, _ := stored["status"].(map[string]any)
	replicas, ready := number(spec["replicas"]), number(status["readyReplicas"])

	if idle := setting.GitPods.IdleTimeout; idle > 0 && !warm && !moving && row.State != repo_model.GitPodScaledToZero {
		scaled, err := repo_model.SetGitPodIdle(held, share, timeutil.TimeStamp(now().Add(-idle).Unix()))
		if err != nil {
			return false, false, err
		}
		if scaled {
			log.Info("Git pods: %s idle for %s, scale to zero", share, idle)
			// the autoscaler first, so it can't scale the Deployment back up
			for _, kind := range []Kind{HPAs, PDBs} {
				if err := c.Delete(held, kind, name); err != nil {
					return false, false, err
				}
			}
			return false, false, c.Scale(held, name, 0)
		}
	}
	autoscale := setting.GitPods.AutoscaleMaxReplicas > 1
	switch row.State {
	case repo_model.GitPodScaledToZero:
		if warm {
			if _, err := repo_model.SetGitPodState(held, share, repo_model.GitPodWaking, repo_model.GitPodScaledToZero); err != nil {
				return false, false, err
			}
			log.Info("Git pods: %s is pinned warm, wake it", share)
			return false, false, c.Scale(held, name, 1)
		}
		if replicas != 0 {
			return false, false, c.Scale(held, name, 0)
		}
		return false, false, nil
	case repo_model.GitPodWaking:
		if replicas == 0 {
			return false, false, c.Scale(held, name, 1)
		}
		if ready > 0 {
			_, err := repo_model.SetGitPodState(held, share, repo_model.GitPodReady, repo_model.GitPodWaking)
			return false, false, err
		}
		return false, false, nil
	}
	if replicas == 0 || !autoscale && replicas != 1 {
		if err := c.Scale(held, name, 1); err != nil {
			return false, false, err
		}
		replicas = 1
	}
	if !autoscale {
		return false, false, nil
	}
	if _, err := c.Apply(held, HPAs, name, hpa(share)); err != nil {
		return false, false, err
	}
	if replicas <= 1 {
		return true, false, nil
	}
	_, err = c.Apply(held, PDBs, name, pdb(share))
	return true, err == nil, err
}

// number reads a JSON number of an object (absent: 0).
func number(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}

func podLabels(share string) map[string]any {
	l := labels(share)
	delete(l, labelManagedBy)
	return l
}

// hpa scales the share's Deployment from one to AUTOSCALE_MAX_REPLICAS pods on CPU. It exists only while the share
// runs: an autoscaler leaves a Deployment at zero replicas alone, but one deleted before the scale-down can't race it.
func hpa(share string) Object {
	return Object{
		"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler", "metadata": meta(gitpod.ServiceName(share), share),
		"spec": map[string]any{
			"scaleTargetRef": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": gitpod.ServiceName(share)},
			"minReplicas":    1,
			"maxReplicas":    setting.GitPods.AutoscaleMaxReplicas,
			"metrics": []any{map[string]any{"type": "Resource", "resource": map[string]any{
				"name": "cpu", "target": map[string]any{"type": "Utilization", "averageUtilization": setting.GitPods.AutoscaleCPUPercent},
			}}},
		},
	}
}

// pdb keeps all but one of a share's pods through a drain, while it runs more than one.
func pdb(share string) Object {
	return Object{
		"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": meta(gitpod.ServiceName(share), share),
		"spec": map[string]any{"maxUnavailable": 1, "selector": map[string]any{"matchLabels": podLabels(share)}},
	}
}
