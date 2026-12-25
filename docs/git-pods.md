# Project Git pods (Kubernetes)

With project Git pods, git over HTTP of a repository in a project, and the heaviest git work of the main instances for it, run in a pod of its own for that project's share, instead of in the main instances ([#651](https://github.com/InfiniteDepo/gitdepo/issues/651)). The first slice made the pods, how the main instances route to them, and the controller that keeps them; the second scales idle pods to zero, wakes them on demand and adds an optional autoscaler. Everything is off by default; with it off, git runs in the main instances as before.

## What runs where

- **Main instances** still authenticate and authorize every git request, take the repository's locks (`repo_write_<id>`, see [high-availability.md](high-availability.md)), check quotas, rate limits and the git operation slots, and record the audit entries. For a repository on a project share (`p-<project id>`, `p-<project id>-o<org id>`, see [storage-layout.md](storage-layout.md)), they then send the git service (`upload-pack` or `receive-pack`, the ref advertisement and the request) to the Git pod of that share and copy its answer back. Repositories on the legacy share, an organization's direct share (`o-…-direct`) and personal shares (`u-…`) are served by the main instances.
- **A project Git pod** (`gitdepo git-pod --share p-12`) mounts its share only, at the same path the main instances have it (`STORAGE_SHARES_ROOT/<share>`), and runs `git upload-pack`/`receive-pack --stateless-rpc` there. It has no database: the hooks git runs (pre-receive, post-receive, proc-receive, push-audit) call the internal API on the pod's own socket (`[server] INTERNAL_LISTENER_PATH`), and the pod relays each call to the main instances (`[git_pods] MAIN_URL` + `/api/git-pod/internal/…`).
- **The controller** runs in every main instance, and is active in one of them, the holder of the global lock `git_pods_controller` (with `[global_lock] SERVICE_TYPE = redis` across instances). The others try again every 5 seconds, so when the leader stops or loses the lock another instance takes over within seconds. Every `RECONCILE_INTERVAL` (default 30 s) it applies, for each project share that a repository is on (trashed ones included) or that a running [move](storage-layout.md#moving-a-repository-to-another-share) copies to:
  - a Secret `<INSTANCE>-git-p-12` with the share's own key (key `SHARE_KEY`, see [tokens](#tokens));
  - a PVC `<INSTANCE>-git-p-12`, `ReadWriteMany`, of `STORAGE_CLASS` or, with `PERSISTENT_VOLUMES`, bound to a PersistentVolume the operator created (see [pre-created volumes](#pre-created-persistentvolumes));
  - a Deployment `<INSTANCE>-git-p-12` of one Git pod (rolling updates start the new pod before stopping the old one), scaled to zero while the share is idle (see [scale to zero](#scale-to-zero-and-wake));
  - a Service `<INSTANCE>-git-p-12` (ClusterIP).

  Every name starts with `INSTANCE` (at most 16 characters, so the longest share still gives a 63-character Service name), so the controller never takes over another object of the namespace.

  Git goes to a share's pod only once the controller made it (the table `git_pod_share`, state `ready`); until then, and for a share without its volume, the main instances run git on their own mount of the share, as with Git pods off.

  It deletes the Deployment, Service and Secret of a share no repository is on any more (the last one moved out, or the project deleted), and its PVC once the share also keeps no old copy of a moved repository (`repo_move.retain_until`). A project moved to another organization therefore gets the pods of its new share as soon as its first repository's move starts, and keeps those of the old share until the last repository has switched. An object is deleted only after it was unwanted in 3 reconciles in a row over at least 10 minutes, and the moves are read before the repositories, so a share that looks unwanted for a moment (a read racing a switch) keeps its pods and volume; a new leader starts that wait again. If applying one share fails, the others are still applied, but nothing is recorded or deleted in that reconcile.

  **Use `reclaimPolicy: Retain`** for the StorageClass (the example classes and the printed PVs do): with `Delete`, deleting a PVC deletes the project's data on the storage. It uses server-side apply, so it repairs objects changed by hand; it only lists and deletes objects with its labels (`app.kubernetes.io/managed-by: gitdepo`, `app.kubernetes.io/instance: <INSTANCE>`, `app.kubernetes.io/name: gitdepo-git-pod`).

## Scale to zero and wake

A share's Git pods are scaled to zero replicas after `[git_pods] IDLE_TIMEOUT` (default `2h`, `0` = never) without git traffic, and the next git request wakes them. The Deployment, Service, Secret and PVC stay; only the pods go.

- **Activity.** Every git request routed to a share writes `git_pod_share.last_activity` before it reads the share's state, at most once a minute per share and instance, and every instance rewrites it about once a minute for each share with a request still in flight (a long clone or push). The write and the scale-down are both conditional UPDATEs of the same row, so a request that recorded its activity first is never scaled down under it, and one that comes after sees the share scaled to zero and wakes it.
- **Scale-down** (the controller, in each reconcile): a share that is `ready` (or `waking`) and whose last activity *and* last state change are older than `IDLE_TIMEOUT` goes to `scaled_to_zero`, its autoscaler and budget are deleted, then its Deployment is scaled to 0. Never for a share with an active [move](storage-layout.md#moving-a-repository-to-another-share) (as source or target), nor for a project pinned warm.
- **Wake** (any main instance, on the request): it moves the share from `scaled_to_zero` to `waking`, scales the Deployment to 1 through the `deployments/scale` subresource, and waits up to `[git_pods] WAKE_TIMEOUT` (default `60s`) until the share's Service answers `/healthz` (the Service only sends to ready pods), then records `ready` and sends git there. The wake happens before the request takes a git operation slot or a lock, and before anything reads the request body. Concurrent requests in one instance share one wake; across instances, a request finding the share `waking` scales it again (a no-op unless the instance that woke it stopped first) and waits for the same pod. A pod that isn't ready in time answers `503` with `Retry-After: 10` and the usual "starting" message; the share stays `waking`, so the next request waits for the same pod, and the controller records `ready` once the Deployment reports a ready pod. A share left `waking` with no traffic is scaled down again after `IDLE_TIMEOUT`. The wake runs only after the request passed the repository's permission check (an anonymous request to a private repository wakes nothing), but anyone may read a public repository, so wakes are limited: a share already `waking` is scaled up again at most once a minute across all instances (requests in between wait for the pending wake), and an instance lets at most 256 requests wait for wakes at once, at most 32 of them for one share (so a share whose pod doesn't start can't hold up the others); any more answer `503` at once. A scale-up the API server refuses puts the share's state back, so the next request tries again at once. A share whose last activity is unknown (a row from before this setting existed) gets the current time instead of being scaled down.
- **Every instance scales directly.** The instances all run with the controller's service account and Role, so a non-leader doesn't need to ask the leader (that would add a round trip or a poll to every wake). Every change of a share's replicas and state, by a waker or by the controller, holds the global lock `git_pod_scale_<share>`, and the controller decides from the row as stored under that lock, so a wake and a scale-down never interleave.
- **Replicas belong to the scale subresource.** The Deployment the controller applies has no `replicas`: they are written only through `deployments/scale` (field manager `gitdepo-scale`) or by the autoscaler, so a reconcile never undoes a wake or the autoscaler. The controller repairs replicas that disagree with the state (scaled to zero: 0; running: 1, or at least 1 with the autoscaler).
- **Pinned warm.** A site admin can keep a project's Git pods running (*Site administration → Storage*, "Keep running"; recorded in the audit log as `admin.git_pod.pinned`/`unpinned`). The flag is on the project (`repo_group.git_pod_warm`), so it covers every share of the project (also its old share during a move to another organization). Pinning a project that is scaled to zero wakes it in the next reconcile.

*Site administration → Storage* lists every share with its state (running, scaled to zero, waking, no volume), its project, its last git activity and the pin.

## Autoscaling and disruption budgets

With `[git_pods] AUTOSCALE_MAX_REPLICAS` of 2 or more (off by default; Helm `gitPods.autoscale.maxReplicas`), each running share gets a HorizontalPodAutoscaler `<INSTANCE>-git-<share>` (`autoscaling/v2`, from 1 to that many pods at `AUTOSCALE_CPU_PERCENT`, default 80, of the container's CPU request; it needs the metrics API, e.g. metrics-server, and a CPU request in `RESOURCES`), and, while the Deployment has more than one replica, a PodDisruptionBudget with `maxUnavailable: 1`, so a drain keeps all but one pod.

An autoscaler with `minReplicas: 1` leaves a Deployment that is at 0 replicas alone (Kubernetes disables autoscaling for a target scaled to zero), but it could race the scale-down: it reads the replicas, the controller scales to 0, the autoscaler writes its own count back. So the controller deletes a share's autoscaler and budget before it scales the share to zero, keeps none while the share is scaled to zero or waking, and creates them again in the first reconcile after the share is ready. They are deleted at once (no grace) when they are no longer wanted, including when autoscaling is turned off; the share is then scaled back to one pod.

## The main instances' git work

Besides git over HTTP, the main instances run git themselves for every page, download and change. This is where the work for a repository on a routed project share goes, and what is moved to its Git pod so far.

### What the main instances run

| Work | Cost | Writes | Where |
| --- | --- | --- | --- |
| Archive builds (zip, tar.gz, bundle) | very high: compresses a whole tree, a bundle packs the whole history | no (only the archive storage) | **Git pod** |
| Raw `.diff`/`.patch` of a commit (web and API) and of a pull request (web and API) | high on large commits and pull requests, unbounded output | no | **Git pod** |
| Rendered diffs (commit, compare, pull request files), blame | high: the diff engine reads every file; the parsing and highlighting are CPU in the main instance either way | no | next |
| Compare, commit lists, history of a file, language stats, code search indexing | medium to high (`git log`/`rev-list` over long histories) | no | next |
| File, tree and README views, raw files, last-commit info | low per request (`cat-file --batch`), many requests | no | main instance (a round trip would cost more than it saves) |
| Merges, rebases, squashes, conflict checks (`TestPullRequest`) | high: temporary clones, `merge-tree` | yes | later |
| Web edits, uploads, branch and tag changes, wiki edits, cherry-picks | low to medium | yes | later |
| Mirror syncs, push mirrors, gc/repack, fsck, moves between shares | high | yes | later |

Reads come first: a read that fails in the pod can be run again in the main instance, so routing them needs no new consistency rule. Writes need the repository's locks to be held across the RPC and the pod to run the same hooks and checks as a push, so they come after, together with the merge path.

### The RPC

Typed operations only (`gitpod.Op`, `POST /op` on the pod): each is one function of `modules/git` with its arguments checked on both sides (`Op.Valid`: a known name, exactly the arguments it takes, commit IDs as lowercase hex only, so nothing can be read as an option or a ref; the pod only builds the one ref it needs, `refs/pull/<n>/head`). There is no endpoint that runs a git command given by the caller. The pod opens the folder named in the request on its own share only (`repostorage.Path`), as for `/git`.

The token is the scheme of git over HTTP, with its own audience (`gitdepo-git-pod-op`), so a git token is no operation token and the other way round: signed with the share's key, naming the share, the repository folder, the operation and a hash of its arguments (the canonical encoding in the `Gitdepo-Op` header, which the pod decodes and re-encodes before it compares), valid once for a minute. As for `/git`, "once" is per pod: a token taken by one pod could be replayed, within its minute, to another replica of the share (autoscaled, or during a rollout), where it runs the same read once more; nothing it returns goes anywhere but to the caller.

The main instance checks permissions before it calls anything: the operations are called from the same handlers and the same archive queue as before, after their permission checks, so a refused request never reaches a pod.

### Wake

An archive build for a signed-in user wakes a share that is scaled to zero (the build runs in the archive queue, the user already waits for it, and the build is heavier than starting a pod). An anonymous one never does, nor does a page view or a raw diff: they run in the pod only while the share's pods are ready, and else in the main instance, at the old cost. Anyone may read a public repository and ask for an archive of any of its commits, so waking for anonymous builds would let any visitor keep a project's pods running (bounded only by the heavy rate limit) and hold an archive worker for up to `WAKE_TIMEOUT` on each; a signed-in user is accountable, and the archive is cached once built. Waking for every view would also make the first view after `IDLE_TIMEOUT` wait up to `WAKE_TIMEOUT`; running locally keeps the main instance's cost bounded by what it was before Git pods. An operation that runs in a pod counts as git activity of the share, so a project in use keeps its pods.

### Streaming, timeouts and fallback

The pod streams git's output as it comes (a bundle too: `git bundle create -` writes to stdout, so no temporary file has to fit on the pod's `/tmp`); the main instance copies it to the response or to the archive storage, without buffering it. The pod answers its status with the first byte: an operation that fails before (an unknown commit: 404, mapped to `git.ErrNotExist`) gets its own status, a failure after it is a trailer, which the reader returns as an error at its end, so a cut-off archive is never stored. The caller's context (the request, or the archive build) bounds the operation in both: a client that goes away cancels the request to the pod, which kills git there. A pod runs at most `[git_pods] MAX_OPERATIONS` (default 4) operations at once and answers any more 503, so archives never queue up there or slow down the pushes it serves. A pod that can't be reached, or answers before any output with 503 (busy, starting), 401 (it refused the token, such as after a `TOKEN_KEY` change it hasn't picked up), 421 (it doesn't have the repository, such as a mount that doesn't match) or another 5xx, makes the main instance run the operation itself (logged as an error unless it was a 503), with the same function, so with Git pods off, for shares that aren't routed and while a share has no ready pod nothing changes. Both run the same image with the same `[git.config]`, so the output is the same bytes.

## Tokens

Only the main instances hold `[git_pods] TOKEN_KEY`. Each share's key is derived from it (HMAC of `gitpod-share:<share>`), and a Git pod gets only its own share's key, from its Secret, in the variable `GITDEPO_GIT_POD_SHARE_KEY` (a pod refuses to start with `TOKEN_KEY` or a key in its config). So a pod can sign tokens for its own share only: whatever runs in it can't reach another project's pod or another project's hooks. The container runs `gitdepo git-pod` directly, not the image's entrypoint (which writes every `GITEA__` variable to the config file): `git-pod` writes the config file itself from the `GITEA__` variables, refusing any key in it, and removes the key variable from its environment before anything starts, so neither the config file nor the environment of git and the hooks (which run as the same user) hold a key.

Every request from a main instance to a Git pod carries a token (HS256, signed with the share's key) naming the share, the repository folder, the git service and a hash of the forwarded hook variables (`Gitdepo-Env`), with a random ID, valid for one minute (5 seconds of clock skew allowed) and checked when the request starts. A Git pod refuses a token for any other share, folder, service or variables, an expired one, one that claims to live longer than a minute, and one whose ID it has already taken. The IDs a pod took are kept in its memory until their tokens expire, so they are per pod: a token taken by one pod could be replayed, within its minute, to the pod's replacement after a restart or to the other pod during a rollout (`maxSurge: 1`). Tokens only travel between the main instances and the pods, inside the cluster. The relay works the other way with tokens of a different audience: the main instances take a relayed call only with a valid relay token, only for the hook routes, and only for a repository whose share is the token's (any other repository answers 403). The relay route answers 404 while `[git_pods] ENABLED` is off.

The relay path is on the main instances' HTTP port: keep `/api/git-pod/` out of the public ingress (it is useless without the key, but has no reason to be reachable from outside). Traffic between the main instances and the Git pods is plain HTTP inside the cluster; restrict it with a NetworkPolicy if the cluster enforces them.

## Settings

```ini
[git_pods]
ENABLED = true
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
WAKE_TIMEOUT = 60s
; 2 or more: a HorizontalPodAutoscaler per share from 1 to this many pods on CPU, and a PodDisruptionBudget while more
; than one runs (0: off)
AUTOSCALE_MAX_REPLICAS = 0
AUTOSCALE_CPU_PERCENT = 80
; how many of the main instances' operations (archives, raw diffs) one Git pod runs at once (1 to 256); the main
; instances run any more themselves
MAX_OPERATIONS = 4
; requests and limits of each Git pod's container (JSON); this is the default
RESOURCES = {"requests": {"cpu": "100m", "memory": "256Mi"}, "limits": {"memory": "2Gi"}}
```

The Git pods get the main instances' `[git.config]` (except `http.*` and `credential.*`, which serve outbound requests and may hold credentials) and `[git.timeout] CLONE` through their environment, so git behaves the same in both.

New repositories must be created in the by-id layout (`[repository] STORAGE_LAYOUT = by-id`) to be on a project share. While a share's pod isn't ready (just created, restarting), git answers `503` with `Retry-After: 10` and "This project's Git server is starting, try again in a moment" (shown by git for a push).

## Pre-created PersistentVolumes

A StorageClass creates a new volume per PVC, so it can't reach a share gitdepo already created, such as an Azure Files share in an organization's account (`STORAGE_PROVIDER = azure`, which therefore requires this mode). A PersistentVolume pointing at it is cluster-scoped, and gitdepo never gets a cluster role: the operator creates the PVs (with Terraform, or once with cluster-admin rights), and the controller only claims them.

With `PERSISTENT_VOLUMES = true` the controller creates each share's PVC with `storageClassName: ""` and `volumeName: <namespace>-<PVC name>` (for example `gitdepo-gitdepo-git-p-12`: PVs are cluster-wide, so the name holds the namespace and the instance). While that PVC isn't `Bound` (the PV doesn't exist, belongs to another claim, or was lost), the share gets no Deployment or Service, an existing one is deleted, the controller logs a warning once (when the state changes), and *Site administration → Storage* lists the share under "Project shares without Git pods" with the PV it waits for. Git for the share keeps running on the main instances. Once the PV is there, the next reconcile binds it and starts the pods. The PVC itself is kept, so it binds as soon as the PV appears.

`gitdepo admin git-pods pv-manifests` prints the PVs of every project share in use (the same shares the controller makes PVCs for), as YAML, to apply with `kubectl apply -f -` or to feed Terraform. It only reads the database and never calls the cluster. Each PV has `claimRef` set to the share's PVC (no other claim can take it), `persistentVolumeReclaimPolicy: Retain` (deleting a PVC or PV never deletes a project's data), the size `STORAGE_SIZE` and the NFS mount options the [mount check](storage-layout.md#git-on-nfs) requires:

- `STORAGE_PROVIDER = azure`: the `file.csi.azure.com` driver with the share's storage account (from `azure_storage_share`), its name in Azure (`<install id>-<share>` in a pool account) and `[repository.azure] RESOURCE_GROUP`. A share not ready in Azure yet is named in a comment and left out: run the command again later, for example from the same job that applies its output.
- `local`: the `nfs.csi.k8s.io` driver; `--nfs-server` and `--nfs-path` give the NFS export of the shares root, each PV takes the share's sub-directory.

Outside the cluster, set `[git_pods] NAMESPACE`. New shares (a new project, a project moved to another organization) need their PV too, so run the command after such changes or on a schedule; until then their repositories are served by the main instances.

## Helm

`gitPods.enabled: true` with `gitPods.existingSecret` (a Secret with `TOKEN_KEY`, `openssl rand -hex 32`) and `gitPods.storageClassName` sets the above, and adds a Role and RoleBinding for the instances' service account: `get`, `list`, `create`, `patch` and `delete` of PVCs, Services, Secrets (the shares' keys), Deployments, HorizontalPodAutoscalers and PodDisruptionBudgets, and `patch` of `deployments/scale`, in the release namespace, nothing else (no cluster-wide rights). `gitPods.idleTimeout`, `gitPods.wakeTimeout` and `gitPods.autoscale` set the settings above. RBAC can't limit a Role to labelled objects, so this lets the instances read and change **every** Secret, PVC, Service and Deployment of the namespace: install the release in a namespace of its own. (The admission policy below limits what they can create, change and delete, not what they can read.) The release name is `INSTANCE`, so it must be at most 16 characters. The StorageClass must be named `<release namespace>-…`. With `gitPods.persistentVolumes: true` (and no `storageClassName`) the PVCs claim pre-created PVs instead, see above.

`gitPods.admissionPolicy.enabled: true` also installs an example `ValidatingAdmissionPolicy` and binding (Kubernetes 1.30 or later; installing it needs cluster-admin rights). For requests of the controller's service account (creates, updates and deletes) it allows only objects with the controller's labels and named `<release>-git-<share>` after their `gitdepo.io/share` label, Opaque Secrets, PVCs of StorageClasses named for the release namespace (`ReadWriteMany`, never created bound to an existing volume or cloned from one, while an update may keep the volume the binder chose; with `persistentVolumes`, only claims of the PV `<release namespace>-<PVC name>` without a StorageClass), ClusterIP Services, and Deployments of the release's image that use only their own share's PVC and Secret (no other `valueFrom` than that Secret, no `envFrom`) and run non-root without a service account (other than `default`) or its token, workload identity, host namespaces or ports, privileges, added capabilities, init or ephemeral containers, with only emptyDir and PVC volumes. Through `deployments/scale` it allows only Deployments named `<release>-git-p-…`, scaled to 0 or 1 pods (the autoscaler, which adds more, runs as the controller manager and isn't matched); autoscalers only of their own share's Deployment, from 1 up to `gitPods.autoscale.maxReplicas`; budgets only with `maxUnavailable: 1` (no `minAvailable`, which could block a drain), selecting exactly their own share's Git pods. A Deployment the controller applies has no replica count of its own, so the policy allows one only up to `max(1, gitPods.autoscale.maxReplicas)`, or an update that doesn't raise it. The policy is checked by the chart tests only as rendered text: run it on a cluster before relying on it.

[`examples/storage-git-pods-azurefile-nfs.yaml`](../helm/gitdepo/examples/storage-git-pods-azurefile-nfs.yaml) has StorageClasses for Azure Files NFS through csi-driver-nfs: each PVC gets the sub-directory named after it, so the Git pod sees the same data as the main instances, with `reclaimPolicy: Retain` (deleting a PVC never deletes a project's data) and the NFS options the [mount check](storage-layout.md#git-on-nfs) requires; the Git pods run that check at start too.

The Git pods meet the Restricted Pod Security Standard: non-root (UID 1000), `RuntimeDefault` seccomp, no privilege escalation, all capabilities dropped, a read-only root file system with emptyDirs for `/var/lib/gitea`, `/run/forgejo` and `/tmp`, and no service account token.

## Not yet

- Git over SSH, and most of the main instances' own git work (rendered diffs, compare, history, blame, merges, web edits, moves) still run in the main instances on their mount of the shares; only git over HTTP, archive builds and raw diffs and patches are routed (see [the main instances' git work](#the-main-instances-git-work)).
- The organization's direct share and personal shares have no pods.
- No drain hand-over for a share with one Git pod (a drain stops it; git answers 503 until the new pod is ready), no PgBouncer.
- The operator guides (sizing, idle timeouts per workload, alerting on wakes that time out).
- The chart's Ingress still sends every path to the instances, `/api/git-pod/` included (an Ingress can't exclude a path portably): block it at the ingress controller.
- The PVs are not created by gitdepo (on purpose: no cluster role); `pv-manifests` prints them for the operator.
- A run on kind should cover: the chart with `gitPods.enabled` and the admission policy, the controller creating and deleting the objects (and the policy refusing a changed one), a push and a clone through a real Git pod with its hooks relayed, a leader pod deleted during reconciliation, a project move switching pods, and with `persistentVolumes` a share without its PV (no pods, git on the main instances) that gets its pods once the printed PV is applied. For scaling: a share scaled to zero after a short `idleTimeout` (the admission policy allowing the scale), a clone and a push that wake it (the first request waits, none fails), a wake that times out on an image that never gets ready (503, `Retry-After`), a pinned project staying up, a long clone outliving `idleTimeout` without being scaled down, and with `autoscale` and metrics-server an autoscaler that scales a share up under load, its budget during a `kubectl drain`, and both gone before the scale to zero.
