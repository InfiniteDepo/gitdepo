# Project Git pods (Kubernetes)

With project Git pods, git over HTTP of a repository in a project runs in a pod of its own for that project's share, instead of in the main instances ([#651](https://github.com/InfiniteDepo/gitdepo/issues/651)). This is the first slice: the pods, how the main instances route to them, and the controller that keeps them. Everything is off by default; with it off, git runs in the main instances as before.

## What runs where

- **Main instances** still authenticate and authorize every git request, take the repository's locks (`repo_write_<id>`, see [high-availability.md](high-availability.md)), check quotas, rate limits and the git operation slots, and record the audit entries. For a repository on a project share (`p-<project id>`, `p-<project id>-o<org id>`, see [storage-layout.md](storage-layout.md)), they then send the git service (`upload-pack` or `receive-pack`, the ref advertisement and the request) to the Git pod of that share and copy its answer back. Repositories on the legacy share, an organization's direct share (`o-…-direct`) and personal shares (`u-…`) are served by the main instances.
- **A project Git pod** (`gitdepo git-pod --share p-12`) mounts its share only, at the same path the main instances have it (`STORAGE_SHARES_ROOT/<share>`), and runs `git upload-pack`/`receive-pack --stateless-rpc` there. It has no database: the hooks git runs (pre-receive, post-receive, proc-receive, push-audit) call the internal API on the pod's own socket (`[server] INTERNAL_LISTENER_PATH`), and the pod relays each call to the main instances (`[git_pods] MAIN_URL` + `/api/git-pod/internal/…`).
- **The controller** runs in every main instance, and is active in one of them, the holder of the global lock `git_pods_controller` (with `[global_lock] SERVICE_TYPE = redis` across instances). The others try again every 5 seconds, so when the leader stops or loses the lock another instance takes over within seconds. Every `RECONCILE_INTERVAL` (default 30 s) it applies, for each project share that a repository is on (trashed ones included) or that a running [move](storage-layout.md#moving-a-repository-to-another-share) copies to:
  - a Secret `<INSTANCE>-git-p-12` with the share's own key (key `SHARE_KEY`, see [tokens](#tokens));
  - a PVC `<INSTANCE>-git-p-12`, `ReadWriteMany`, of `STORAGE_CLASS` or, with `PERSISTENT_VOLUMES`, bound to a PersistentVolume the operator created (see [pre-created volumes](#pre-created-persistentvolumes));
  - a Deployment `<INSTANCE>-git-p-12` of one Git pod (rolling updates start the new pod before stopping the old one);
  - a Service `<INSTANCE>-git-p-12` (ClusterIP).

  Every name starts with `INSTANCE` (at most 16 characters, so the longest share still gives a 63-character Service name), so the controller never takes over another object of the namespace.

  Git goes to a share's pod only once the controller made it (the table `git_pod_share`, state `ready`); until then, and for a share without its volume, the main instances run git on their own mount of the share, as with Git pods off.

  It deletes the Deployment, Service and Secret of a share no repository is on any more (the last one moved out, or the project deleted), and its PVC once the share also keeps no old copy of a moved repository (`repo_move.retain_until`). A project moved to another organization therefore gets the pods of its new share as soon as its first repository's move starts, and keeps those of the old share until the last repository has switched. An object is deleted only after it was unwanted in 3 reconciles in a row over at least 10 minutes, and the moves are read before the repositories, so a share that looks unwanted for a moment (a read racing a switch) keeps its pods and volume; a new leader starts that wait again. If applying one share fails, the others are still applied, but nothing is recorded or deleted in that reconcile.

  **Use `reclaimPolicy: Retain`** for the StorageClass (the example classes and the printed PVs do): with `Delete`, deleting a PVC deletes the project's data on the storage. It uses server-side apply, so it repairs objects changed by hand; it only lists and deletes objects with its labels (`app.kubernetes.io/managed-by: gitdepo`, `app.kubernetes.io/instance: <INSTANCE>`, `app.kubernetes.io/name: gitdepo-git-pod`).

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

`gitPods.enabled: true` with `gitPods.existingSecret` (a Secret with `TOKEN_KEY`, `openssl rand -hex 32`) and `gitPods.storageClassName` sets the above, and adds a Role and RoleBinding for the instances' service account: `get`, `list`, `create`, `patch` and `delete` of PVCs, Services, Secrets (the shares' keys) and Deployments in the release namespace, nothing else (no cluster-wide rights). RBAC can't limit a Role to labelled objects, so this lets the instances read and change **every** Secret, PVC, Service and Deployment of the namespace: install the release in a namespace of its own. (The admission policy below limits what they can create, change and delete, not what they can read.) The release name is `INSTANCE`, so it must be at most 16 characters. The StorageClass must be named `<release namespace>-…`. With `gitPods.persistentVolumes: true` (and no `storageClassName`) the PVCs claim pre-created PVs instead, see above.

`gitPods.admissionPolicy.enabled: true` also installs an example `ValidatingAdmissionPolicy` and binding (Kubernetes 1.30 or later; installing it needs cluster-admin rights). For requests of the controller's service account (creates, updates and deletes) it allows only objects with the controller's labels and named `<release>-git-<share>` after their `gitdepo.io/share` label, Opaque Secrets, PVCs of StorageClasses named for the release namespace (`ReadWriteMany`, never created bound to an existing volume or cloned from one, while an update may keep the volume the binder chose; with `persistentVolumes`, only claims of the PV `<release namespace>-<PVC name>` without a StorageClass), ClusterIP Services, and Deployments of the release's image that use only their own share's PVC and Secret (no other `valueFrom` than that Secret, no `envFrom`) and run non-root without a service account (other than `default`) or its token, workload identity, host namespaces or ports, privileges, added capabilities, init or ephemeral containers, with only emptyDir and PVC volumes. The policy is checked by the chart tests only as rendered text: run it on a cluster before relying on it.

[`examples/storage-git-pods-azurefile-nfs.yaml`](../helm/gitdepo/examples/storage-git-pods-azurefile-nfs.yaml) has StorageClasses for Azure Files NFS through csi-driver-nfs: each PVC gets the sub-directory named after it, so the Git pod sees the same data as the main instances, with `reclaimPolicy: Retain` (deleting a PVC never deletes a project's data) and the NFS options the [mount check](storage-layout.md#git-on-nfs) requires; the Git pods run that check at start too.

The Git pods meet the Restricted Pod Security Standard: non-root (UID 1000), `RuntimeDefault` seccomp, no privilege escalation, all capabilities dropped, a read-only root file system with emptyDirs for `/var/lib/gitea`, `/run/forgejo` and `/tmp`, and no service account token.

## Not yet

- Git over SSH, and the main instances' own git work (pages, diffs, merges, web edits, moves) still run in the main instances on their mount of the shares; only git over HTTP is routed.
- The organization's direct share and personal shares have no pods.
- No HorizontalPodAutoscaler, no scale to zero or wake on request, no pinning warm, no PodDisruptionBudget or drain hand-over for the Git pods, no PgBouncer.
- The chart's Ingress still sends every path to the instances, `/api/git-pod/` included (an Ingress can't exclude a path portably): block it at the ingress controller.
- The PVs are not created by gitdepo (on purpose: no cluster role); `pv-manifests` prints them for the operator.
- A run on kind should cover: the chart with `gitPods.enabled` and the admission policy, the controller creating and deleting the objects (and the policy refusing a changed one), a push and a clone through a real Git pod with its hooks relayed, a leader pod deleted during reconciliation, a project move switching pods, and with `persistentVolumes` a share without its PV (no pods, git on the main instances) that gets its pods once the printed PV is applied.
