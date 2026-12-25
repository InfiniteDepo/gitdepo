# Git pods (Kubernetes)

With Git pods, git over HTTP of a repository runs in a pod of its own for the repository's share (a project's share by default, and with `[git_pods] SHARE_KINDS` also an organization's direct share and personal shares, see [share kinds](#share-kinds)), instead of in the main instances ([#651](https://github.com/InfiniteDepo/gitdepo/issues/651)). The first slice made the pods, how the main instances route to them, and the controller that keeps them; the second scales idle pods to zero, wakes them on demand and adds an optional autoscaler; the third adds the other kinds of shares. Everything is off by default; with it off, git runs in the main instances as before.

## What runs where

- **Main instances** still authenticate and authorize every git request, take the repository's locks (`repo_write_<id>`, see [high-availability.md](high-availability.md)), check quotas, rate limits and the git operation slots, and record the audit entries. For a repository on a routed share (a project share `p-<project id>` or `p-<project id>-o<org id>`, and with `SHARE_KINDS` an organization's direct share `o-<org id>-direct` or a personal share `u-<user id>`, see [storage-layout.md](storage-layout.md)), they then send the git service (`upload-pack` or `receive-pack`, the ref advertisement and the request) to the Git pod of that share and copy its answer back. Repositories on the legacy share and on shares of a kind not in `SHARE_KINDS` are served by the main instances.
- **A Git pod** (`gitdepo git-pod --share p-12`, or `o-3-direct`, `u-7`) mounts its share only, at the same path the main instances have it (`STORAGE_SHARES_ROOT/<share>`), and runs `git upload-pack`/`receive-pack --stateless-rpc` there. It has no database: the hooks git runs (pre-receive, post-receive, proc-receive, push-audit) call the internal API on the pod's own socket (`[server] INTERNAL_LISTENER_PATH`), and the pod relays each call to the main instances (`[git_pods] MAIN_URL` + `/api/git-pod/internal/…`).
- **The controller** runs in every main instance, and is active in one of them, the holder of the global lock `git_pods_controller` (with `[global_lock] SERVICE_TYPE = redis` across instances). The others try again every 5 seconds, so when the leader stops or loses the lock another instance takes over within seconds. Every `RECONCILE_INTERVAL` (default 30 s) it applies, for each share of a routed kind that a repository is on (trashed ones included) or that a running [move](storage-layout.md#moving-a-repository-to-another-share) copies to:
  - a Secret `<INSTANCE>-git-p-12` with the share's own key (key `SHARE_KEY`, see [tokens](#tokens));
  - a PVC `<INSTANCE>-git-p-12`, `ReadWriteMany`, of `STORAGE_CLASS` or, with `PERSISTENT_VOLUMES`, bound to a PersistentVolume the operator created (see [pre-created volumes](#pre-created-persistentvolumes));
  - a Deployment `<INSTANCE>-git-p-12` of one Git pod (rolling updates start the new pod before stopping the old one), scaled to zero while the share is idle (see [scale to zero](#scale-to-zero-and-wake));
  - a Service `<INSTANCE>-git-p-12` (ClusterIP).

  Every name starts with `INSTANCE` (at most 16 characters, so the longest share still gives a 63-character Service name), so the controller never takes over another object of the namespace.

  Git goes to a share's pod only once the controller made it (the table `git_pod_share`, state `ready`); until then, and for a share without its volume, the main instances run git on their own mount of the share, as with Git pods off.

  It deletes the Deployment, Service and Secret of a share no repository is on any more (the last one moved out, or the project or owner deleted: a deleted user's or organization's repositories go with it, and their share's objects with them), and its PVC once the share also keeps no old copy of a moved repository (`repo_move.retain_until`). A project moved to another organization therefore gets the pods of its new share as soon as its first repository's move starts, and keeps those of the old share until the last repository has switched. An object is deleted only after it was unwanted in 3 reconciles in a row over at least 10 minutes, and the moves are read before the repositories, so a share that looks unwanted for a moment (a read racing a switch) keeps its pods and volume; a new leader starts that wait again. If applying one share fails, the others are still applied, but nothing is recorded or deleted in that reconcile.

  **Use `reclaimPolicy: Retain`** for the StorageClass (the example classes and the printed PVs do): with `Delete`, deleting a PVC deletes the project's data on the storage. It uses server-side apply, so it repairs objects changed by hand; it only lists and deletes objects with its labels (`app.kubernetes.io/managed-by: gitdepo`, `app.kubernetes.io/instance: <INSTANCE>`, `app.kubernetes.io/name: gitdepo-git-pod`).

## Scale to zero and wake

A share's Git pods are scaled to zero replicas after `[git_pods] IDLE_TIMEOUT` (default `2h`, `0` = never) without git traffic, and the next git request wakes them. The Deployment, Service, Secret and PVC stay; only the pods go.

- **Activity.** Every git request routed to a share writes `git_pod_share.last_activity` before it reads the share's state, at most once a minute per share and instance, and every instance rewrites it about once a minute for each share with a request still in flight (a long clone or push). The write and the scale-down are both conditional UPDATEs of the same row, so a request that recorded its activity first is never scaled down under it, and one that comes after sees the share scaled to zero and wakes it.
- **Scale-down** (the controller, in each reconcile): a share that is `ready` (or `waking`) and whose last activity *and* last state change are older than `IDLE_TIMEOUT` goes to `scaled_to_zero`, its autoscaler and budget are deleted, then its Deployment is scaled to 0. Never for a share with an active [move](storage-layout.md#moving-a-repository-to-another-share) (as source or target), nor for a project pinned warm.
- **Wake** (any main instance, on the request): it moves the share from `scaled_to_zero` to `waking`, scales the Deployment to 1 through the `deployments/scale` subresource, and waits up to `[git_pods] WAKE_TIMEOUT` (default `60s`) until the share's Service answers `/healthz` (the Service only sends to ready pods), then records `ready` and sends git there. The wake happens before the request takes a git operation slot or a lock, and before anything reads the request body. Concurrent requests in one instance share one wake; across instances, a request finding the share `waking` scales it again (a no-op unless the instance that woke it stopped first) and waits for the same pod. A pod that isn't ready in time answers `503` with `Retry-After: 10` and the usual "starting" message; the share stays `waking`, so the next request waits for the same pod, and the controller records `ready` once the Deployment reports a ready pod. A share left `waking` with no traffic is scaled down again after `IDLE_TIMEOUT`. The wake runs only after the request passed the repository's permission check (an anonymous request to a private repository wakes nothing), but anyone may read a public repository, so wakes are limited: a share already `waking` is scaled up again at most once a minute across all instances (requests in between wait for the pending wake), and an instance lets at most 256 requests wait for wakes at once, at most 32 of them for one share (so a share whose pod doesn't start can't hold up the others); any more answer `503` at once. A scale-up the API server refuses puts the share's state back, so the next request tries again at once. A share whose last activity is unknown (a row from before this setting existed) gets the current time instead of being scaled down.
- **Every instance scales directly.** The instances all run with the controller's service account and Role, so a non-leader doesn't need to ask the leader (that would add a round trip or a poll to every wake). Every change of a share's replicas and state, by a waker or by the controller, holds the global lock `git_pod_scale_<share>`, and the controller decides from the row as stored under that lock, so a wake and a scale-down never interleave.
- **Replicas belong to the scale subresource.** The Deployment the controller applies has no `replicas`: they are written only through `deployments/scale` (field manager `gitdepo-scale`) or by the autoscaler, so a reconcile never undoes a wake or the autoscaler. The controller repairs replicas that disagree with the state (scaled to zero: 0; running: 1, or at least 1 with the autoscaler).
- **Pinned warm.** A site admin can keep a project's Git pods running (*Site administration → Storage*, "Keep running"; recorded in the audit log as `admin.git_pod.pinned`/`unpinned`). The flag is on the project (`repo_group.git_pod_warm`), so it covers every share of the project (also its old share during a move to another organization). Pinning a project that is scaled to zero wakes it in the next reconcile.

*Site administration → Storage* lists every share with its state (running, scaled to zero, waking, no volume), its project or owner, its last git activity and the pin (projects only).

## Share kinds

`[git_pods] SHARE_KINDS` (Helm `gitPods.shareKinds`) lists the kinds of shares that get Git pods: `project` (the default, and the only kind before this setting existed), `org_direct` and `personal`. Turning a kind on makes the controller create the objects of each of its shares in the next reconcile; until a share's pods are ready, git keeps running on the main instances. Turning a kind off sends its git back to the main instances at once, and the controller deletes its pods, Services and Secrets after the usual grace. It keeps the PVC of every share that still holds repositories or kept copies, whatever its kind, so turning the kind on again reuses the same volume (with `PERSISTENT_VOLUMES` the PV stays bound to it).

- **`org_direct`**: one share per organization with repositories outside its projects (`o-<org id>-direct`). Pods, idle timeout and autoscaling work as for a project share; it can't be pinned warm (the pin is a project's), so it uses `IDLE_TIMEOUT`. A repository [moved](storage-layout.md#moving-a-repository-to-another-share) between a project share and the direct share switches pods like a project move: the target's pods are made as soon as the move starts, and the source's go once no repository and no kept copy is left on it.
- **`personal`**: one share per user with repositories (`u-<user id>`). An installation can have many, each with its own Deployment, Service, Secret and PVC (and a PV with `PERSISTENT_VOLUMES`), so they rely on scale to zero: they are scaled to zero after `PERSONAL_IDLE_TIMEOUT` (default `15m`) instead of `IDLE_TIMEOUT`, and can't be pinned. Expect the wake delay on a user's first git request after a pause, and the objects to count against the namespace's quotas. Leave it off unless one pod per user is wanted. Every reconcile applies about four objects per share (PVC, Secret, Deployment, Service) to the API server, so with thousands of personal shares raise `RECONCILE_INTERVAL` (for example to `5m`); a share whose apply fails keeps its state and objects and doesn't hold up the others.

The chart's admission policy allows creating and changing only the objects of the kinds in `gitPods.shareKinds`, so turn a kind on in the chart (not only in `app.ini`). It allows deleting the objects of every kind, so the controller can still remove the pods of a kind taken off the list.

## Autoscaling and disruption budgets

With `[git_pods] AUTOSCALE_MAX_REPLICAS` of 2 or more (off by default; Helm `gitPods.autoscale.maxReplicas`), each running share gets a HorizontalPodAutoscaler `<INSTANCE>-git-<share>` (`autoscaling/v2`, from 1 to that many pods at `AUTOSCALE_CPU_PERCENT`, default 80, of the container's CPU request; it needs the metrics API, e.g. metrics-server, and a CPU request in `RESOURCES`), and, while the Deployment has more than one replica, a PodDisruptionBudget with `maxUnavailable: 1`, so a drain keeps all but one pod.

An autoscaler with `minReplicas: 1` leaves a Deployment that is at 0 replicas alone (Kubernetes disables autoscaling for a target scaled to zero), but it could race the scale-down: it reads the replicas, the controller scales to 0, the autoscaler writes its own count back. So the controller deletes a share's autoscaler and budget before it scales the share to zero, keeps none while the share is scaled to zero or waking, and creates them again in the first reconcile after the share is ready. They are deleted at once (no grace) when they are no longer wanted, including when autoscaling is turned off; the share is then scaled back to one pod.

## Tokens

Only the main instances hold `[git_pods] TOKEN_KEY`. Each share's key is derived from it (HMAC of `gitpod-share:<share>`), and a Git pod gets only its own share's key, from its Secret, in the variable `GITDEPO_GIT_POD_SHARE_KEY` (a pod refuses to start with `TOKEN_KEY` or a key in its config). So a pod can sign tokens for its own share only: whatever runs in it can't reach another share's pod or hooks. The container runs `gitdepo git-pod` directly, not the image's entrypoint (which writes every `GITEA__` variable to the config file): `git-pod` writes the config file itself from the `GITEA__` variables, refusing any key in it, and removes the key variable from its environment before anything starts, so neither the config file nor the environment of git and the hooks (which run as the same user) hold a key.

Every request from a main instance to a Git pod carries a token (HS256, signed with the share's key) naming the share, the repository folder, the git service and a hash of the forwarded hook variables (`Gitdepo-Env`), with a random ID, valid for one minute (5 seconds of clock skew allowed) and checked when the request starts. A Git pod refuses a token for any other share, folder, service or variables, an expired one, one that claims to live longer than a minute, and one whose ID it has already taken. The IDs a pod took are kept in its memory until their tokens expire, so they are per pod: a token taken by one pod could be replayed, within its minute, to the pod's replacement after a restart or to the other pod during a rollout (`maxSurge: 1`). Tokens only travel between the main instances and the pods, inside the cluster. The relay works the other way with tokens of a different audience: the main instances take a relayed call only with a valid relay token, only for the hook routes, and only for a repository whose share is the token's (any other repository answers 403); a relay token for a share of a kind not in `SHARE_KINDS` is refused (401). The relay route answers 404 while `[git_pods] ENABLED` is off.

The relay path is on the main instances' HTTP port: keep `/api/git-pod/` out of the public ingress (it is useless without the key, but has no reason to be reachable from outside). Traffic between the main instances and the Git pods is plain HTTP inside the cluster; restrict it with a NetworkPolicy if the cluster enforces them.

## Settings

```ini
[git_pods]
ENABLED = true
; the kinds of shares that get Git pods: project, org_direct (an organization's repositories outside projects),
; personal (one share per user with repositories)
SHARE_KINDS = project
; required: the image of the Git pods (the same as the instances'), their StorageClass, the main instances' URL for
; the relay
IMAGE = ghcr.io/infinitedepo/gitdepo:<version>
STORAGE_CLASS = gitdepo-git-shares
; instead of STORAGE_CLASS: bind each PVC to the PersistentVolume <namespace>-<INSTANCE>-git-<share>, created by the operator
; (required with [repository] STORAGE_PROVIDER = azure)
PERSISTENT_VOLUMES = false
STORAGE_SIZE = 100Gi
MAIN_URL = http://gitdepo-http.gitdepo.svc:3000/
; at least 32 characters, the same in every main instance (from a Secret); never given to the Git pods
TOKEN_KEY =
; the namespace of the objects (default: the instance's own) and the value of their app.kubernetes.io/instance label,
; which starts their names: at most 16 characters, starting with a letter
NAMESPACE =
INSTANCE = gitdepo
PORT = 3000
RECONCILE_INTERVAL = 30s
; scale a share's Git pods to zero after this long without git traffic (0: never, else at least 10m), and how long a git
; request waits for them to start again
IDLE_TIMEOUT = 2h
; the same for personal shares (0: never, else at least 10m)
PERSONAL_IDLE_TIMEOUT = 15m
WAKE_TIMEOUT = 60s
; 2 or more: a HorizontalPodAutoscaler per share from 1 to this many pods on CPU, and a PodDisruptionBudget while more
; than one runs (0: off)
AUTOSCALE_MAX_REPLICAS = 0
AUTOSCALE_CPU_PERCENT = 80
; requests and limits of each Git pod's container (JSON); this is the default
RESOURCES = {"requests": {"cpu": "100m", "memory": "256Mi"}, "limits": {"memory": "2Gi"}}
```

The Git pods get the main instances' `[git.config]` (except `http.*` and `credential.*`, which serve outbound requests and may hold credentials) and `[git.timeout] CLONE` through their environment, so git behaves the same in both.

New repositories must be created in the by-id layout (`[repository] STORAGE_LAYOUT = by-id`) to be on a project, organization direct or personal share. While a share's pod isn't ready (just created, restarting), git answers `503` with `Retry-After: 10` and "This repository's Git server is starting, try again in a moment" (shown by git for a push).

## Pre-created PersistentVolumes

A StorageClass creates a new volume per PVC, so it can't reach a share gitdepo already created, such as an Azure Files share in an organization's account (`STORAGE_PROVIDER = azure`, which therefore requires this mode). A PersistentVolume pointing at it is cluster-scoped, and gitdepo never gets a cluster role: the operator creates the PVs (with Terraform, or once with cluster-admin rights), and the controller only claims them.

With `PERSISTENT_VOLUMES = true` the controller creates each share's PVC with `storageClassName: ""` and `volumeName: <namespace>-<PVC name>` (for example `gitdepo-gitdepo-git-p-12`: PVs are cluster-wide, so the name holds the namespace and the instance). While that PVC isn't `Bound` (the PV doesn't exist, belongs to another claim, or was lost), the share gets no Deployment or Service, an existing one is deleted, the controller logs a warning once (when the state changes), and *Site administration → Storage* lists the share under "Shares without Git pods" with the PV it waits for. Git for the share keeps running on the main instances. Once the PV is there, the next reconcile binds it and starts the pods. The PVC itself is kept, so it binds as soon as the PV appears.

`gitdepo admin git-pods pv-manifests` prints the PVs of every share of a kind in `SHARE_KINDS` that the controller makes a PVC for, and of every share of a kind taken off the list whose PVC it keeps (state `volume_kept` on the admin storage page), so a prune of a regenerated set never drops a volume in use; a kind that was never on gives no PVs, as YAML, to apply with `kubectl apply -f -` or to feed Terraform. It only reads the database and never calls the cluster. Each PV has `claimRef` set to the share's PVC (no other claim can take it), `persistentVolumeReclaimPolicy: Retain` (deleting a PVC or PV never deletes a project's data), the size `STORAGE_SIZE` and the NFS mount options the [mount check](storage-layout.md#git-on-nfs) requires:

- `STORAGE_PROVIDER = azure`: the `file.csi.azure.com` driver with the share's storage account (from `azure_storage_share`), its name in Azure (`<install id>-<share>` in a pool account) and `[repository.azure] RESOURCE_GROUP`. A share not ready in Azure yet is named in a comment and left out: run the command again later, for example from the same job that applies its output.
- `local`: the `nfs.csi.k8s.io` driver; `--nfs-server` and `--nfs-path` give the NFS export of the shares root, each PV takes the share's sub-directory.

Outside the cluster, set `[git_pods] NAMESPACE`. New shares (a new project, a project moved to another organization, an organization's or user's first repository with those kinds routed) need their PV too, so run the command after such changes or on a schedule; until then their repositories are served by the main instances.

## Helm

`gitPods.enabled: true` with `gitPods.existingSecret` (a Secret with `TOKEN_KEY`, `openssl rand -hex 32`) and `gitPods.storageClassName` sets the above, and adds a Role and RoleBinding for the instances' service account: `get`, `list`, `create`, `patch` and `delete` of PVCs, Services, Secrets (the shares' keys), Deployments, HorizontalPodAutoscalers and PodDisruptionBudgets, and `patch` of `deployments/scale`, in the release namespace, nothing else (no cluster-wide rights). `gitPods.shareKinds`, `gitPods.idleTimeout`, `gitPods.personalIdleTimeout`, `gitPods.wakeTimeout` and `gitPods.autoscale` set the settings above. RBAC can't limit a Role to labelled objects, so this lets the instances read and change **every** Secret, PVC, Service and Deployment of the namespace: install the release in a namespace of its own. (The admission policy below limits what they can create, change and delete, not what they can read.) The release name is `INSTANCE`, so it must be at most 16 characters. The StorageClass must be named `<release namespace>-…`. With `gitPods.persistentVolumes: true` (and no `storageClassName`) the PVCs claim pre-created PVs instead, see above.

`gitPods.admissionPolicy.enabled: true` also installs an example `ValidatingAdmissionPolicy` and binding (Kubernetes 1.30 or later; installing it needs cluster-admin rights). For requests of the controller's service account (creates, updates and deletes) it allows only objects with the controller's labels and named `<release>-git-<share>` after their `gitdepo.io/share` label (a share of a kind in `gitPods.shareKinds`), Opaque Secrets, PVCs of StorageClasses named for the release namespace (`ReadWriteMany`, never created bound to an existing volume or cloned from one, while an update may keep the volume the binder chose; with `persistentVolumes`, only claims of the PV `<release namespace>-<PVC name>` without a StorageClass), ClusterIP Services, and Deployments of the release's image that use only their own share's PVC and Secret (no other `valueFrom` than that Secret, no `envFrom`) and run non-root without a service account (other than `default`) or its token, workload identity, host namespaces or ports, privileges, added capabilities, init or ephemeral containers, with only emptyDir and PVC volumes. Through `deployments/scale` it allows only Deployments named `<release>-git-<share>` for a share of a kind in `gitPods.shareKinds`, scaled to 0 or 1 pods (the autoscaler, which adds more, runs as the controller manager and isn't matched); autoscalers only of their own share's Deployment, from 1 up to `gitPods.autoscale.maxReplicas`; budgets only with `maxUnavailable: 1` (no `minAvailable`, which could block a drain), selecting exactly their own share's Git pods. A Deployment the controller applies has no replica count of its own, so the policy allows one only up to `max(1, gitPods.autoscale.maxReplicas)`, or an update that doesn't raise it. The policy is checked by the chart tests only as rendered text: run it on a cluster before relying on it.

[`examples/storage-git-pods-azurefile-nfs.yaml`](../helm/gitdepo/examples/storage-git-pods-azurefile-nfs.yaml) has StorageClasses for Azure Files NFS through csi-driver-nfs: each PVC gets the sub-directory named after it, so the Git pod sees the same data as the main instances, with `reclaimPolicy: Retain` (deleting a PVC never deletes a project's data) and the NFS options the [mount check](storage-layout.md#git-on-nfs) requires; the Git pods run that check at start too.

The Git pods have no database connection, so PgBouncer (`pgbouncer.enabled`, see [high-availability.md](high-availability.md#pgbouncer)) changes nothing for them: it sits between the main instances (and search pods) and PostgreSQL, and the Git pods reach the database only through the main instances' relay.

The Git pods meet the Restricted Pod Security Standard: non-root (UID 1000), `RuntimeDefault` seccomp, no privilege escalation, all capabilities dropped, a read-only root file system with emptyDirs for `/var/lib/gitea`, `/run/forgejo` and `/tmp`, and no service account token.

## Not yet

- Git over SSH, and the main instances' own git work (pages, diffs, merges, web edits, moves) still run in the main instances on their mount of the shares; only git over HTTP is routed.
- No drain hand-over for a share with one Git pod (a drain stops it; git answers 503 until the new pod is ready).
- Per-workload idle timeouts (one `IDLE_TIMEOUT` for every project and organization share and one `PERSONAL_IDLE_TIMEOUT` for every personal share; pin a busy project warm instead). Sizing, alerts and the drain procedure for AKS are in the [production runbook](runbooks/aks-production.md).
- Git pods take no node selector or tolerations from the chart, so they schedule on any node that fits.
- The chart's Ingress still sends every path to the instances, `/api/git-pod/` included (an Ingress can't exclude a path portably): block it at the ingress controller.
- The PVs are not created by gitdepo (on purpose: no cluster role); `pv-manifests` prints them for the operator.
- A run on kind should cover: the chart with `gitPods.enabled` and the admission policy, the controller creating and deleting the objects (and the policy refusing a changed one), a push and a clone through a real Git pod with its hooks relayed, a leader pod deleted during reconciliation, a project move switching pods, and with `persistentVolumes` a share without its PV (no pods, git on the main instances) that gets its pods once the printed PV is applied. For scaling: a share scaled to zero after a short `idleTimeout` (the admission policy allowing the scale), a clone and a push that wake it (the first request waits, none fails), a wake that times out on an image that never gets ready (503, `Retry-After`), a pinned project staying up, a long clone outliving `idleTimeout` without being scaled down, and with `autoscale` and metrics-server an autoscaler that scales a share up under load, its budget during a `kubectl drain`, and both gone before the scale to zero.
