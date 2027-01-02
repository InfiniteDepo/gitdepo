// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package gitpods keeps the Git pods of an installation on Kubernetes (docs/git-pods.md): one instance, the leader,
// makes a PVC, a Deployment of Git pods and a Service for each share of a routed kind ([git_pods] SHARE_KINDS)
// repositories are on, and removes those of shares that no repository uses any more.
package gitpods

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"

	"xorm.io/builder"
)

const (
	labelName      = "app.kubernetes.io/name"
	labelInstance  = "app.kubernetes.io/instance"
	labelManagedBy = "app.kubernetes.io/managed-by"
	labelShare     = "gitdepo.io/share"
	managedBy      = "gitdepo"
	podName        = "gitdepo-git-pod"
	leaderLock     = "git_pods_controller"
)

// leaderRetry is how often an instance that isn't the leader tries to become it.
var leaderRetry = 5 * time.Second

// Init starts the controller loop of this instance with [git_pods] ENABLED: it reconciles only while it is the leader.
func Init(ctx context.Context) error {
	if !setting.GitPods.Enabled {
		return nil
	}
	c, err := newInClusterClient(gitpod.Namespace())
	if err != nil {
		return err
	}
	Kube = c
	go Run(graceful.GetManager().ShutdownContext(), c)
	go touchInFlight(graceful.GetManager().ShutdownContext())
	return nil
}

// Run tries to become the leader (the global lock leaderLock) until ctx is done, and reconciles every
// [git_pods] RECONCILE_INTERVAL while it is. The lock is released at shutdown, and lost when Redis can't renew it,
// so another instance takes over within leaderRetry.
func Run(ctx context.Context, c Client) {
	for {
		ok, held, release, err := globallock.TryLock(ctx, leaderLock)
		if err != nil {
			log.Error("Git pods: take the controller lock: %v", err)
		} else if ok {
			log.Info("Git pods: this instance is the controller")
			lead(held, c)
			release()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(leaderRetry):
		}
	}
}

func lead(ctx context.Context, c Client) {
	t := time.NewTicker(setting.GitPods.ReconcileInterval)
	defer t.Stop()
	for {
		if err := Reconcile(ctx, c); err != nil && ctx.Err() == nil {
			log.Error("Git pods: reconcile: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// shareLike are the LIKE patterns of each kind of share (gitpod.ShareKind checks the exact form).
var shareLike = map[string]string{
	setting.GitPodShareProject:   "p-%",
	setting.GitPodShareOrgDirect: "o-%-direct",
	setting.GitPodSharePersonal:  "u-%",
}

// shareCond matches the shares of col of any kind (gitpod.ShareKind checks the exact form).
func shareCond(col string) builder.Cond {
	cond := builder.NewCond()
	for _, kind := range slices.Sorted(maps.Keys(shareLike)) {
		cond = cond.Or(builder.Like{col, shareLike[kind]})
	}
	return cond
}

// kinds keeps the shares of a kind in want, sorted and once each.
func kinds(shares []string, want map[string]bool) []string {
	shares = slices.DeleteFunc(slices.Clone(shares), func(s string) bool { return !want[gitpod.ShareKind(s)] })
	return slices.Compact(slices.Sorted(slices.Values(shares)))
}

var allKinds = map[string]bool{setting.GitPodShareProject: true, setting.GitPodShareOrgDirect: true, setting.GitPodSharePersonal: true}

// afterMovesRead runs between the reads of wantedShares, for tests of the order.
var afterMovesRead = func() {}

// wantedShares returns the shares of the kinds in [git_pods] SHARE_KINDS that need Git pods: every share a
// repository is on (trashed repositories too, they can come back) and the target of every running move, so its pods
// are ready at the switch. volumes adds the shares that only keep old copies of moved repositories: their PVC stays
// until the copies are removed. inUse is volumes over every kind of share: a PVC of a share that still holds data is
// never deleted, also when its kind is no longer in SHARE_KINDS (it is used again when the kind comes back). The
// moves are read before the repositories: a switch between the reads then shows its target in one or the other. A
// deleted owner's or project's share has no repository left, so its objects go.
func wantedShares(ctx context.Context) (pods, volumes, inUse []string, err error) {
	var moving, kept []string
	if err := db.GetEngine(ctx).Table("repo_move").Where(builder.Gt{"active": 0}.And(shareCond("target_share"))).
		Distinct("target_share").Find(&moving); err != nil {
		return nil, nil, nil, err
	}
	if err := db.GetEngine(ctx).Table("repo_move").Where(builder.Gt{"retain_until": 0}.And(shareCond("source_share"))).
		Distinct("source_share").Find(&kept); err != nil {
		return nil, nil, nil, err
	}
	afterMovesRead()
	var repos []string
	if err := db.GetEngine(ctx).Table("repository").Where(shareCond("storage_share")).Distinct("storage_share").Find(&repos); err != nil {
		return nil, nil, nil, err
	}
	all := append(append(repos, moving...), kept...)
	pods = kinds(append(slices.Clone(repos), moving...), setting.GitPods.ShareKinds)
	return pods, kinds(all, setting.GitPods.ShareKinds), kinds(all, allKinds), nil
}

// An object is deleted only once it was unwanted in gcRounds reconciles in a row over at least gcGrace, so a share
// that looks unwanted for a moment (a read racing a switch) keeps its pods and volume.
var (
	gcGrace  = 10 * time.Minute
	gcRounds = 3
	now      = time.Now
)

// unwanted is when each object (kind/name) was first found unwanted, and in how many reconciles since. It is kept by
// the leader only: a new leader starts the grace again.
var unwanted = struct {
	sync.Mutex
	since map[string]unwantedSince
}{since: map[string]unwantedSince{}}

type unwantedSince struct {
	first  time.Time
	rounds int
}

// due records that the objects in names but not in keep are unwanted and returns those past their grace; it forgets
// every other object of kind.
func due(kind Kind, names, keep []string) []string {
	unwanted.Lock()
	defer unwanted.Unlock()
	t := now()
	var ready []string
	listed := map[string]bool{}
	for _, name := range names {
		key := kind.Resource + "/" + name
		if slices.Contains(keep, name) {
			continue
		}
		listed[key] = true
		u, ok := unwanted.since[key]
		if !ok {
			u.first = t
		}
		u.rounds++
		unwanted.since[key] = u
		if u.rounds >= gcRounds && t.Sub(u.first) >= gcGrace {
			ready = append(ready, name)
		}
	}
	for key := range unwanted.since {
		if strings.HasPrefix(key, kind.Resource+"/") && !listed[key] {
			delete(unwanted.since, key)
		}
	}
	return ready
}

// Reconcile makes the objects in the namespace match the wanted shares: it applies the PVC of each, and the key
// Secret, Deployment and Service of each whose PVC can be used, records which shares have Git pods (git goes to them
// only then), then deletes the pods, Services and Secrets of the other shares and the PVCs of shares that keep no data
// any more, each after its grace. A share that fails keeps its recorded state and its objects and doesn't stop the
// others; nothing is recorded or deleted when the wanted shares can't be read.
func Reconcile(ctx context.Context, c Client) error {
	pods, volumes, inUse, err := wantedShares(ctx)
	if err != nil {
		return err
	}
	var errs []error
	var failed []string
	bound := make(map[string]bool, len(volumes))
	for _, share := range volumes {
		stored, err := c.Apply(ctx, PVCs, gitpod.ServiceName(share), pvc(share))
		if err != nil {
			errs = append(errs, err)
			failed = append(failed, share)
			continue
		}
		status, _ := stored["status"].(map[string]any)
		phase, _ := status["phase"].(string)
		bound[share] = !setting.GitPods.PersistentVolumes || phase == "Bound"
	}
	states := make(map[string]string, len(pods))
	podNames := make([]string, 0, len(pods))
	deployments := make(map[string]Object, len(pods))
	for _, share := range pods {
		if slices.Contains(failed, share) {
			continue
		}
		if !bound[share] {
			states[share] = repo_model.GitPodNoVolume
			continue
		}
		stored, err := applyPods(ctx, c, share)
		if err != nil {
			errs = append(errs, err)
			failed = append(failed, share)
			continue
		}
		states[share] = repo_model.GitPodReady
		podNames = append(podNames, gitpod.ServiceName(share))
		deployments[share] = stored
	}
	// a share of a kind that is off and holds data keeps its PVC; its row says so, for pv-manifests
	var off []string
	for _, share := range inUse {
		if !slices.Contains(volumes, share) {
			off = append(off, share)
		}
	}
	var pvcs []string
	if len(off) > 0 {
		if pvcs, err = c.List(ctx, PVCs, selector()); err != nil {
			errs = append(errs, err)
			failed = append(failed, off...)
		}
	}
	for _, share := range off {
		if slices.Contains(pvcs, gitpod.ServiceName(share)) {
			states[share] = repo_model.GitPodVolumeKept
		}
	}
	if len(failed) > 0 {
		// a share that failed keeps its state (and so its routing) until a reconcile gets through
		rows, err := repo_model.FindGitPodShares(ctx)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, r := range rows {
			if slices.Contains(failed, r.Share) && (slices.Contains(pods, r.Share) || slices.Contains(off, r.Share)) {
				states[r.Share] = r.State
			}
		}
	}
	// git leaves the pods before they are deleted
	changed, err := repo_model.SetGitPodShares(ctx, states)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, share := range changed {
		if states[share] == repo_model.GitPodNoVolume {
			log.Warn("Git pods: the PVC %s is not bound to the PersistentVolume %s: git for the share runs on the main instances", gitpod.ServiceName(share), PVName(share))
		}
	}
	hpaNames, pdbNames, scaled, err := scaleShares(ctx, c, deployments)
	if err != nil {
		errs = append(errs, err)
	}
	for _, share := range failed {
		podNames = append(podNames, gitpod.ServiceName(share))
		hpaNames = append(hpaNames, gitpod.ServiceName(share))
		pdbNames = append(pdbNames, gitpod.ServiceName(share))
	}
	volumeNames := make([]string, 0, len(inUse))
	for _, share := range inUse {
		volumeNames = append(volumeNames, gitpod.ServiceName(share))
	}
	// the pods before their volumes; a share whose Deployment can't be deleted keeps its other objects
	var held []string
	for _, gc := range []struct {
		kind Kind
		keep []string
		now  bool // no grace: an autoscaler or budget is made again in the next reconcile
	}{{HPAs, hpaNames, true}, {PDBs, pdbNames, true}, {Deployments, podNames, false}, {Services, podNames, false}, {Secrets, podNames, false}, {PVCs, volumeNames, false}} {
		if gc.now && !scaled {
			continue // the autoscalers and budgets to keep aren't known
		}
		names, err := c.List(ctx, gc.kind, selector())
		if err != nil {
			errs = append(errs, err)
			if gc.kind == Deployments {
				break // the volumes only after their pods are gone
			}
			continue
		}
		var gone []string
		if gc.now {
			gone = slices.DeleteFunc(names, func(name string) bool { return slices.Contains(gc.keep, name) })
		} else {
			gone = due(gc.kind, names, append(slices.Clone(gc.keep), held...))
		}
		for _, name := range gone {
			log.Info("Git pods: delete %s %s", gc.kind.Resource, name)
			if err := c.Delete(ctx, gc.kind, name); err != nil {
				errs = append(errs, err)
				if gc.kind == Deployments {
					held = append(held, name)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// applyPods applies the share's key Secret, Deployment and Service and returns the Deployment as stored.
func applyPods(ctx context.Context, c Client, share string) (Object, error) {
	key, err := gitpod.ShareKey(share)
	if err != nil {
		return nil, err
	}
	name := gitpod.ServiceName(share)
	var stored Object
	for _, o := range []struct {
		kind Kind
		obj  Object
	}{{Secrets, secret(share, key)}, {Deployments, deployment(share)}, {Services, service(share)}} {
		applied, err := c.Apply(ctx, o.kind, name, o.obj)
		if err != nil {
			return nil, err
		}
		if o.kind == Deployments {
			stored = applied
		}
	}
	return stored, nil
}

// gitPodProjects reads the projects with Git pod settings of their own (a variable for tests).
var gitPodProjects = repo_model.GitPodProjects

// scaleShares runs scaleShare for every share with Git pods, and returns the autoscalers and budgets to keep; scaled
// is false when it couldn't run at all, so none may be deleted.
func scaleShares(ctx context.Context, c Client, deployments map[string]Object) (hpas, pdbs []string, scaled bool, err error) {
	projects, err := gitPodProjects(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	var errs []error
	for _, share := range slices.Sorted(maps.Keys(deployments)) {
		hpaKept, pdbKept, err := scaleShare(ctx, c, share, deployments[share], projects[repo_model.ShareProjectID(share)])
		if err != nil {
			errs = append(errs, err)
			hpaKept, pdbKept = true, true // kept until a reconcile gets through
		}
		if hpaKept {
			hpas = append(hpas, gitpod.ServiceName(share))
		}
		if pdbKept {
			pdbs = append(pdbs, gitpod.ServiceName(share))
		}
	}
	return hpas, pdbs, true, errors.Join(errs...)
}

// PVName is the PersistentVolume a share's PVC is bound to with [git_pods] PERSISTENT_VOLUMES: the operator creates
// it (`gitdepo admin git-pods pv-manifests`), the controller only claims it. PVs are cluster-wide, so the name holds
// the namespace and the instance; a PV name may be a DNS subdomain of up to 253 characters, so it needs no cut.
func PVName(share string) string {
	return gitpod.Namespace() + "-" + gitpod.ServiceName(share)
}

func selector() string {
	return labelManagedBy + "=" + managedBy + "," + labelInstance + "=" + setting.GitPods.Instance + "," + labelName + "=" + podName
}

func labels(share string) map[string]any {
	return map[string]any{labelName: podName, labelInstance: setting.GitPods.Instance, labelManagedBy: managedBy, labelShare: share}
}

func meta(name, share string) map[string]any {
	return map[string]any{"name": name, "namespace": gitpod.Namespace(), "labels": labels(share)}
}

// pvc is the share's volume. It is named like the share, so a StorageClass can name its directory or file share
// after ${pvc.metadata.name}: the same storage the main instances mount at STORAGE_SHARES_ROOT/<share>. With
// PERSISTENT_VOLUMES it claims the PersistentVolume PVName(share) and no StorageClass.
func pvc(share string) Object {
	spec := map[string]any{
		"accessModes":      []string{"ReadWriteMany"},
		"storageClassName": setting.GitPods.StorageClass,
		"resources":        map[string]any{"requests": map[string]any{"storage": setting.GitPods.StorageSize}},
	}
	if setting.GitPods.PersistentVolumes {
		spec["storageClassName"] = ""
		spec["volumeName"] = PVName(share)
	}
	return Object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": meta(gitpod.ServiceName(share), share), "spec": spec}
}

// secret holds the share's key, the only one its Git pods get: they can sign tokens for their own share only.
func secret(share, key string) Object {
	return Object{
		"apiVersion": "v1", "kind": "Secret", "metadata": meta(gitpod.ServiceName(share), share), "type": "Opaque",
		"data": map[string]any{"SHARE_KEY": base64.StdEncoding.EncodeToString([]byte(key))},
	}
}

func service(share string) Object {
	sel := labels(share)
	delete(sel, labelManagedBy)
	return Object{
		"apiVersion": "v1", "kind": "Service", "metadata": meta(gitpod.ServiceName(share), share),
		"spec": map[string]any{
			"type":     "ClusterIP",
			"selector": sel,
			"ports":    []any{map[string]any{"name": "git", "port": setting.GitPods.Port, "targetPort": "git"}},
		},
	}
}

func env(name, value string) map[string]any {
	return map[string]any{"name": name, "value": value}
}

// envKey encodes a key for environment-to-ini: every character but letters, digits and "_" as _0X<hex>_.
func envKey(key string) string {
	var b strings.Builder
	for _, c := range []byte(key) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_0X%02X_", c)
		}
	}
	return b.String()
}

// gitEnv gives a Git pod the git settings of the main instances: [git.config] (but http.* and credential.*, which
// may hold credentials and serve only outbound requests) and the clone timeout.
func gitEnv() []any {
	vars := []any{env("GITEA__GIT_0X2E_TIMEOUT__CLONE", strconv.Itoa(setting.Git.Timeout.Clone))}
	for _, key := range slices.Sorted(maps.Keys(setting.GitConfig.Options)) {
		if !strings.HasPrefix(key, "http.") && !strings.HasPrefix(key, "credential.") {
			vars = append(vars, env("GITEA__GIT_0X2E_CONFIG__"+envKey(key), setting.GitConfig.Options[key]))
		}
	}
	return vars
}

// spread puts a share's Git pods on different zones, then nodes, where the cluster has them: a preference, so a small
// cluster still runs them all. Each rollout counts only its own pods.
func spread(podLabels map[string]any) []any {
	var constraints []any
	for _, key := range []string{"topology.kubernetes.io/zone", "kubernetes.io/hostname"} {
		constraints = append(constraints, map[string]any{
			"maxSkew": 1, "topologyKey": key, "whenUnsatisfiable": "ScheduleAnyway",
			"labelSelector": map[string]any{"matchLabels": podLabels}, "matchLabelKeys": []string{"pod-template-hash"},
		})
	}
	return constraints
}

// deployment runs the share's Git pod: `gitdepo git-pod`, non-root and within the Restricted Pod Security Standard,
// with the share at the path the main instances have it and every path the hooks need (the repository root, the
// config file, which `git-pod` writes from the GITEA__ variables) on emptyDirs.
func deployment(share string) Object {
	podLabels := labels(share)
	delete(podLabels, labelManagedBy)
	port := strconv.Itoa(setting.GitPods.Port)
	sharesRoot := setting.RepoSharesRoot()
	return Object{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": meta(gitpod.ServiceName(share), share),
		"spec": map[string]any{
			// no replicas: they are the scale subresource's (scaleShare, wake, the autoscaler), never the apply's
			"selector": map[string]any{"matchLabels": podLabels},
			// the volume is ReadWriteMany: the new pod is ready before the old one stops
			"strategy": map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxUnavailable": 0, "maxSurge": 1}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": podLabels},
				"spec": map[string]any{
					"automountServiceAccountToken":  false,
					"topologySpreadConstraints":     spread(podLabels),
					"enableServiceLinks":            false,
					"terminationGracePeriodSeconds": 600, // a long clone finishes
					"securityContext": map[string]any{
						"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000,
						"seccompProfile": map[string]any{"type": "RuntimeDefault"},
					},
					"containers": []any{map[string]any{
						"name":  "git",
						"image": setting.GitPods.Image,
						// not the image's entrypoint: it would write every GITEA__ variable to the config file
						"command":   []string{"/usr/bin/dumb-init", "--", "/usr/local/bin/gitea", "git-pod", "--share", share, "--listen", ":" + port},
						"resources": setting.GitPods.Resources,
						"env": append([]any{
							env("GITEA_APP_INI", setting.CustomConf),
							env("GITEA__SECURITY__INSTALL_LOCK", "true"),
							env("GITEA__SERVER__INTERNAL_LISTENER_PATH", "/run/forgejo/private/internal.sock"),
							env("GITEA__REPOSITORY__ROOT", setting.RepoRootPath),
							env("GITEA__REPOSITORY__STORAGE_SHARES_ROOT", sharesRoot),
							env("GITEA__REPOSITORY__STORAGE_MOUNT_CHECK", setting.RepoStorage.MountCheck),
							env("GITEA__GIT_PODS__MAIN_URL", setting.GitPods.MainURL),
							env("GITEA__GIT_PODS__MAX_OPERATIONS", strconv.Itoa(setting.GitPods.MaxOperations)),
							map[string]any{"name": gitpod.ShareKeyEnv, "valueFrom": map[string]any{
								"secretKeyRef": map[string]any{"name": gitpod.ServiceName(share), "key": "SHARE_KEY"},
							}},
						}, gitEnv()...),
						"ports":          []any{map[string]any{"name": "git", "containerPort": setting.GitPods.Port}},
						"readinessProbe": map[string]any{"httpGet": map[string]any{"path": "/healthz", "port": "git"}, "periodSeconds": 5},
						"livenessProbe":  map[string]any{"tcpSocket": map[string]any{"port": "git"}, "periodSeconds": 20, "failureThreshold": 6},
						"securityContext": map[string]any{
							"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "runAsNonRoot": true,
							"capabilities": map[string]any{"drop": []string{"ALL"}},
						},
						"volumeMounts": []any{
							map[string]any{"name": "data", "mountPath": "/var/lib/gitea"},
							map[string]any{"name": "run", "mountPath": "/run/forgejo"},
							map[string]any{"name": "tmp", "mountPath": "/tmp"},
							map[string]any{"name": "share", "mountPath": filepath.Join(sharesRoot, share)},
						},
					}},
					"volumes": []any{
						map[string]any{"name": "data", "emptyDir": map[string]any{}},
						map[string]any{"name": "run", "emptyDir": map[string]any{}},
						map[string]any{"name": "tmp", "emptyDir": map[string]any{}},
						map[string]any{"name": "share", "persistentVolumeClaim": map[string]any{"claimName": gitpod.ServiceName(share)}},
					},
				},
			},
		},
	}
}
