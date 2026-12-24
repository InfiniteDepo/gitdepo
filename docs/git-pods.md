# Project Git pods (Kubernetes)

With project Git pods, git over HTTP of a repository in a project runs in a pod of its own for that project's share, instead of in the main instances ([#651](https://github.com/InfiniteDepo/gitdepo/issues/651)). This is the first slice: the pods, how the main instances route to them, and the controller that keeps them. Everything is off by default; with it off, git runs in the main instances as before.

## What runs where

- **Main instances** still authenticate and authorize every git request, take the repository's locks (`repo_write_<id>`, see [high-availability.md](high-availability.md)), check quotas, rate limits and the git operation slots, and record the audit entries. For a repository on a project share (`p-<project id>`, `p-<project id>-o<org id>`, see [storage-layout.md](storage-layout.md)), they then send the git service (`upload-pack` or `receive-pack`, the ref advertisement and the request) to the Git pod of that share and copy its answer back. Repositories on the legacy share, an organization's direct share (`o-…-direct`) and personal shares (`u-…`) are served by the main instances.
- **A project Git pod** (`gitdepo git-pod --share p-12`) mounts its share only, at the same path the main instances have it (`STORAGE_SHARES_ROOT/<share>`), and runs `git upload-pack`/`receive-pack --stateless-rpc` there. It has no database: the hooks git runs (pre-receive, post-receive, proc-receive, push-audit) call the internal API on the pod's own socket (`[server] INTERNAL_LISTENER_PATH`), and the pod relays each call to the main instances (`[git_pods] MAIN_URL` + `/api/git-pod/internal/…`).
- **The controller** runs in every main instance, and is active in one of them, the holder of the global lock `git_pods_controller` (with `[global_lock] SERVICE_TYPE = redis` across instances). The others try again every 5 seconds, so when the leader stops or loses the lock another instance takes over within seconds. Every `RECONCILE_INTERVAL` (default 30 s) it applies, for each project share that a repository is on (trashed ones included) or that a running [move](storage-layout.md#moving-a-repository-to-another-share) copies to:
  - a PVC named after the share (`p-12`) of `STORAGE_CLASS`, `ReadWriteMany`;
  - a Deployment `git-p-12` of one Git pod (rolling updates start the new pod before stopping the old one);
  - a Service `git-p-12` (ClusterIP).

  It deletes the Deployment and Service of a share no repository is on any more (the last one moved out, or the project deleted), and its PVC once the share also keeps no old copy of a moved repository (`repo_move.retain_until`). A project moved to another organization therefore gets the pods of its new share as soon as its first repository's move starts, and keeps those of the old share until the last repository has switched. It uses server-side apply, so it repairs objects changed by hand; it only lists and deletes objects with its labels (`app.kubernetes.io/managed-by: gitdepo`, `app.kubernetes.io/instance: <INSTANCE>`, `app.kubernetes.io/name: gitdepo-git-pod`).

## Tokens

Every request from a main instance to a Git pod carries a token (HS256, `[git_pods] TOKEN_KEY`) naming the share, the repository folder and the git service, valid for one minute and checked when the request starts. A Git pod refuses a token for any other share, folder or service, an expired one and one that claims to live longer than a minute. The relay works the other way with tokens of a different audience: the main instances take a relayed call only with a valid relay token, only for the hook routes, and only for a repository whose share is the token's (any other repository answers 403). The relay route answers 404 while `[git_pods] ENABLED` is off.

The relay path is on the main instances' HTTP port: keep `/api/git-pod/` out of the public ingress (it is useless without the key, but has no reason to be reachable from outside). Traffic between the main instances and the Git pods is plain HTTP inside the cluster; restrict it with a NetworkPolicy if the cluster enforces them.

## Settings

```ini
[git_pods]
ENABLED = true
; required: the image of the Git pods (the same as the instances'), their StorageClass, the main instances' URL for
; the relay, and the Secret holding TOKEN_KEY for the pods' environment
IMAGE = ghcr.io/infinitedepo/gitdepo:<version>
STORAGE_CLASS = gitdepo-git-shares
STORAGE_SIZE = 100Gi
MAIN_URL = http://gitdepo-http.gitdepo.svc:3000/
SECRET_NAME = gitdepo-git-pods
; at least 32 characters, the same in every instance (from the Secret)
TOKEN_KEY =
; the namespace of the objects (default: the instance's own) and the value of their app.kubernetes.io/instance label
NAMESPACE =
INSTANCE = gitdepo
PORT = 3000
RECONCILE_INTERVAL = 30s
```

New repositories must be created in the by-id layout (`[repository] STORAGE_LAYOUT = by-id`) to be on a project share. While a share's pod isn't ready (just created, restarting), git answers `503` with `Retry-After: 10` and "This project's Git server is starting, try again in a moment" (shown by git for a push).

## Helm

`gitPods.enabled: true` with `gitPods.existingSecret` (a Secret with `TOKEN_KEY`, `openssl rand -hex 32`) and `gitPods.storageClassName` sets the above, and adds a Role and RoleBinding for the instances' service account: `get`, `list`, `create`, `patch` and `delete` of PVCs, Services and Deployments in the release namespace, nothing else (no Secrets, no cluster-wide rights). The StorageClass must be named `<release namespace>-…`.

`gitPods.admissionPolicy.enabled: true` also installs an example `ValidatingAdmissionPolicy` and binding (Kubernetes 1.30 or later; installing it needs cluster-admin rights). For requests of the controller's service account it allows only objects with the controller's labels, PVCs of StorageClasses named for the release namespace (`ReadWriteMany`, never bound to an existing volume or cloned from one), ClusterIP Services, and Deployments of the release's image that run non-root without a service account token, host namespaces, privileges, added capabilities, init or ephemeral containers, with only emptyDir and PVC volumes.

[`examples/storage-git-pods-azurefile-nfs.yaml`](../helm/gitdepo/examples/storage-git-pods-azurefile-nfs.yaml) has StorageClasses for Azure Files NFS through csi-driver-nfs: each PVC gets the sub-directory named after it, so the Git pod sees the same data as the main instances, with `reclaimPolicy: Retain` (deleting a PVC never deletes a project's data) and the NFS options the [mount check](storage-layout.md#git-on-nfs) requires; the Git pods run that check at start too.

The Git pods meet the Restricted Pod Security Standard: non-root (UID 1000), `RuntimeDefault` seccomp, no privilege escalation, all capabilities dropped, a read-only root file system with emptyDirs for `/var/lib/gitea`, `/run/forgejo` and `/tmp`, and no service account token.

## Not yet

- Git over SSH, and the main instances' own git work (pages, diffs, merges, web edits, moves) still run in the main instances on their mount of the shares; only git over HTTP is routed.
- The organization's direct share and personal shares have no pods.
- No HorizontalPodAutoscaler, no scale to zero or wake on request, no pinning warm, no PodDisruptionBudget or drain hand-over for the Git pods, no PgBouncer.
- Mapping a share to its PVC when gitdepo itself creates the Azure Files shares (`STORAGE_PROVIDER = azure`, one account per organization) needs a PersistentVolume per share, which is cluster-scoped; the example classes cover the `local` provider on one NFS share.
- A run on kind should cover: the chart with `gitPods.enabled` and the admission policy, the controller creating and deleting the objects (and the policy refusing a changed one), a push and a clone through a real Git pod with its hooks relayed, a leader pod deleted during reconciliation, and a project move switching pods.
