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

// IdleTimeout is how long the share's Git pods run without git traffic: the project's own idle time for a project
// share whose project has one (project may be nil), [git_pods] PERSONAL_IDLE_TIMEOUT for a personal share,
// IDLE_TIMEOUT for the others (0: never scaled to zero).
func IdleTimeout(share string, project *repo_model.RepoGroup) time.Duration {
	if project != nil && project.GitPodIdleTimeout > 0 {
		return time.Duration(project.GitPodIdleTimeout) * time.Second
	}
	if gitpod.ShareKind(share) == setting.GitPodSharePersonal {
		return setting.GitPods.PersonalIdleTimeout
	}
	return setting.GitPods.IdleTimeout
}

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
	// wakeEvery is how often, across instances, a share that is waking is scaled up again: requests in between wait
	// for the pod the first wake started.
	wakeEvery = time.Minute
	// maxWakeWaiters is how many requests of this instance may wait for wakes at once; more answer 503 at once.
	maxWakeWaiters = 256
	// maxShareWakeWaiters is how many of them may wait for one share, so one share whose pod doesn't start can't
	// take every slot from the others.
	maxShareWakeWaiters = 32
)

// touchShare writes a share's activity; tests replace it.
var touchShare = repo_model.TouchGitPodShare

// activity counts this instance's git requests in flight per share, when it last wrote each share's activity, and
// the writes running now.
var activity = struct {
	sync.Mutex
	inFlight map[string]int
	written  map[string]time.Time
	writing  map[string]chan struct{}
}{inFlight: map[string]int{}, written: map[string]time.Time{}, writing: map[string]chan struct{}{}}

// touch makes sure the share's activity was written within touchEvery: it writes it, or waits for the write another
// request of this instance runs. A write counts only once it succeeded, so no request goes on before its activity is
// stored (else the controller could scale the share down under it).
func touch(ctx context.Context, share string) {
	for {
		activity.Lock()
		if now().Sub(activity.written[share]) < touchEvery {
			activity.Unlock()
			return
		}
		if ch := activity.writing[share]; ch != nil {
			activity.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return
			}
		}
		ch := make(chan struct{})
		activity.writing[share] = ch
		activity.Unlock()

		t := now()
		err := touchShare(ctx, share)
		activity.Lock()
		delete(activity.writing, share)
		if err == nil {
			activity.written[share] = t
		}
		activity.Unlock()
		close(ch)
		if err != nil {
			log.Error("Git pods: record activity of %s: %v", share, err)
		}
		return
	}
}

// touchInFlight keeps the activity of shares with git requests in flight in this instance recent, so a long clone or
// push is never scaled down under it: every share's last activity is at most about touchEvery old while it has one.
// It forgets the writes of shares without requests.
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
		for share, at := range activity.written {
			if activity.inFlight[share] == 0 && now().Sub(at) >= touchEvery {
				delete(activity.written, share)
			}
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
	return use(ctx, share, true)
}

func init() {
	gitpod.Use = use // the main instances' own git operations (gitpod.RunOp) ask through it
}

func use(ctx context.Context, share string, mayWake bool) (inPod bool, done func(), err error) {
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
	if !mayWake {
		return false, done, nil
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

// wakes are the wakes running in this instance (concurrent requests for a share share one) and the requests
// waiting for them.
var wakes = struct {
	sync.Mutex
	calls    map[string]*wakeCall
	waiters  int
	perShare map[string]int
}{calls: map[string]*wakeCall{}, perShare: map[string]int{}}

// wake scales the share's Git pods back up and waits for them to be ready, at most WAKE_TIMEOUT, or until ctx ends.
func wake(ctx context.Context, share string) error {
	wakes.Lock()
	if wakes.waiters >= maxWakeWaiters || wakes.perShare[share] >= maxShareWakeWaiters {
		wakes.Unlock()
		return fmt.Errorf("%w: too many requests waiting for Git pods", gitpod.ErrUnavailable)
	}
	wakes.waiters++
	wakes.perShare[share]++
	defer func() {
		wakes.Lock()
		wakes.waiters--
		if wakes.perShare[share]--; wakes.perShare[share] == 0 {
			delete(wakes.perShare, share)
		}
		wakes.Unlock()
	}()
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

// scaleUp moves a share that is scaled to zero to waking and scales its Deployment to MIN_REPLICAS pods. A share already
// waking is scaled again (in case the instance that woke it stopped before it could) only once its state is
// wakeEvery old, so a share gets at most one scale-up a minute however many requests arrive.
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
	case row.State == repo_model.GitPodWaking && now().Sub(row.Since.AsTime()) < wakeEvery:
		return nil // woken a moment ago: wait for that pod
	case row.State == repo_model.GitPodScaledToZero:
		log.Info("Git pods: wake %s", share)
	}
	// since moves: the next scale-up waits wakeEvery
	if _, err := repo_model.SetGitPodState(held, share, repo_model.GitPodWaking, repo_model.GitPodScaledToZero, repo_model.GitPodWaking); err != nil {
		return err
	}
	err = errors.New("no Kubernetes client")
	if Kube != nil {
		err = Kube.Scale(held, gitpod.ServiceName(share), setting.GitPods.MinReplicas)
	}
	if err != nil {
		// nothing was scaled: put the state back, so the next request tries again at once
		if rerr := repo_model.RestoreGitPodState(held, share, row.State, row.Since); rerr != nil {
			log.Error("Git pods: restore the state of %s: %v", share, rerr)
		}
		return fmt.Errorf("%w: %v", gitpod.ErrUnavailable, err)
	}
	return nil
}

// scaleShare decides the replicas of one share with Git pods, under its scale lock, from its state as stored now:
// it scales an idle share to zero (never a pinned one or one a move is on; requests in flight keep their share's
// activity recent), wakes a pinned one, repairs replicas that differ from the state, records a waking share whose
// pods are ready, and applies the share's HorizontalPodAutoscaler and PodDisruptionBudget. It returns whether the
// share keeps them. stored is the share's Deployment as last applied; project holds the Git pod settings of the
// share's project, nil when it has none.
func scaleShare(ctx context.Context, c Client, share string, stored Object, project *repo_model.RepoGroup) (hpaKept, pdbKept bool, err error) {
	held, release, err := globallock.Lock(ctx, scaleLock(share))
	if err != nil {
		return false, false, err
	}
	defer release()
	warm := project != nil && project.GitPodWarm
	row, err := repo_model.GetGitPodShare(held, share)
	if err != nil || row == nil || !repo_model.GitPodHasPods(row.State) {
		return false, false, err
	}
	name := gitpod.ServiceName(share)
	spec, _ := stored["spec"].(map[string]any)
	replicas := number(spec["replicas"])

	// a share whose activity is unknown (from before the upgrade) is active now, not idle
	if row.LastActivity == 0 {
		if _, err := repo_model.SetGitPodActivityKnown(held, share); err != nil {
			return false, false, err
		}
	} else if idle := IdleTimeout(share, project); idle > 0 && !warm && row.State != repo_model.GitPodScaledToZero {
		// read under the lock: a move that started during the reconcile keeps the share running too
		moving, err := repo_model.HasActiveRepoMoveOnShare(held, share)
		if err != nil {
			return false, false, err
		}
		scaled := false
		if !moving {
			if scaled, err = repo_model.SetGitPodIdle(held, share, timeutil.TimeStamp(now().Add(-idle).Unix())); err != nil {
				return false, false, err
			}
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
			return false, false, c.Scale(held, name, setting.GitPods.MinReplicas)
		}
		if replicas != 0 {
			return false, false, c.Scale(held, name, 0)
		}
		return false, false, nil
	case repo_model.GitPodWaking:
		if replicas == 0 {
			return false, false, c.Scale(held, name, setting.GitPods.MinReplicas)
		}
		// the Deployment's ready count may be older than the wake: ask the pod itself
		if gitpod.Healthy(held, share) {
			_, err := repo_model.SetGitPodState(held, share, repo_model.GitPodReady, repo_model.GitPodWaking)
			return false, false, err
		}
		return false, false, nil
	}
	if replicas < setting.GitPods.MinReplicas || !autoscale && replicas != setting.GitPods.MinReplicas {
		if err := c.Scale(held, name, setting.GitPods.MinReplicas); err != nil {
			return false, false, err
		}
		replicas = setting.GitPods.MinReplicas
	}
	if autoscale {
		if _, err := c.Apply(held, HPAs, name, hpa(share)); err != nil {
			return false, false, err
		}
	}
	if replicas <= 1 {
		return autoscale, false, nil
	}
	_, err = c.Apply(held, PDBs, name, pdb(share))
	return autoscale, err == nil, err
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

// hpa scales the share's Deployment from MIN_REPLICAS to AUTOSCALE_MAX_REPLICAS pods on CPU. It exists only while the share
// runs: an autoscaler leaves a Deployment at zero replicas alone, but one deleted before the scale-down can't race it.
func hpa(share string) Object {
	return Object{
		"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler", "metadata": meta(gitpod.ServiceName(share), share),
		"spec": map[string]any{
			"scaleTargetRef": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": gitpod.ServiceName(share)},
			"minReplicas":    setting.GitPods.MinReplicas,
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
