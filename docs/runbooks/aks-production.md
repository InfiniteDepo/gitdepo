# Runbook: gitdepo on AKS for about 2,000 users

This runbook installs and runs gitdepo on Azure Kubernetes Service with the chart's production example, [`helm/gitdepo/examples/values-aks-production.yaml`](../../helm/gitdepo/examples/values-aks-production.yaml) ([#169](https://github.com/InfiniteDepo/gitdepo/issues/169)). It assumes release `gitdepo` in namespace `gitdepo`. Background: [high-availability.md](../high-availability.md), [git-pods.md](../git-pods.md), [storage-layout.md](../storage-layout.md), [code-search.md](../code-search.md), [backups.md](../backups.md) and the [chart README](../../helm/gitdepo/README.md).

What runs where:

| Part | Where | Count |
| --- | --- | --- |
| gitdepo instances (web, API, SSH, git of repositories outside projects, controller of the Git pods) | AKS user pool `gitdepo` | 3, one per zone |
| PgBouncer (transaction pooling) | AKS user pool | 2 |
| Search pods (zoekt) | AKS user pool, one zone-redundant disk each | 2 |
| Project Git pods (git over HTTP of repositories in projects) | AKS, any node | two per project share in use, in different zones where possible, 0 while idle |
| PostgreSQL | Azure Database for PostgreSQL flexible server | 1 primary + zone-redundant standby |
| Redis (locks, queues, cache, sessions) | Azure Cache for Redis | 1 (Premium: with replica) |
| Repositories (and project shares as sub-directories) | Azure Files Premium NFS share | 1 share |
| Attachments, LFS, packages, avatars, archives, Actions data, repository bundles | Azure Blob Storage | 1 account |
| Off-cluster copy of the bundles | Azure Blob Storage, another region | 1 account |

## Prerequisites

Create these first (Terraform, Bicep or by hand). Everything is private: one virtual network, private endpoints or VNet integration, no public database or Redis endpoint.

**AKS**

- Kubernetes 1.30 or later (the Git pods' admission policy needs `ValidatingAdmissionPolicy` GA), three availability zones, Azure CNI Overlay (pod CIDR `10.244.0.0/16`, which the example trusts as proxy range; change `config.security.REVERSE_PROXY_TRUSTED_PROXIES` if yours differs) with a network policy engine (`--network-policy azure`, `cilium` or `calico`: without one AKS ignores the chart's NetworkPolicies, so any pod could reach the instances and PgBouncer and, inside the trusted proxy range, set a forged `X-Forwarded-For`), OIDC issuer and workload identity enabled, metrics-server (built in).
- System pool: 3 × `Standard_D4ds_v5`, one per zone, `CriticalAddonsOnly` taint.
- User pool `gitdepo` (the example's `nodeSelector: agentpool: gitdepo`): `Standard_D8ds_v5`, zones 1-3, cluster autoscaler 3 to 9 nodes. At the example's requests (3 × 2 CPU instances, 2 × 1 CPU search pods, 2 × 0.25 CPU PgBouncer, 0.25 CPU per running Git pod) three nodes are about half full; the rest is for rolling updates (`maxSurge: 1`), a lost zone and Git pods. Git pods take no node selector from the chart, so leave the system pool's taint on or they may land there.
- Add-ons in the cluster: [csi-driver-nfs](https://github.com/kubernetes-csi/csi-driver-nfs) (for the Git pod volumes; AKS doesn't ship it), cert-manager, an ingress controller (ingress-nginx or the AKS application routing add-on), Azure Monitor managed Prometheus and Container insights.

**PostgreSQL flexible server**

- PostgreSQL 16, General Purpose `Standard_D4ds_v5` (4 vCores, 16 GiB), zone-redundant high availability, 512 GiB Premium SSD (storage autogrow on), backup retention 35 days, geo-redundant backup if the region pair allows it, VNet integration (private access).
- Server parameters: `require_secure_transport = on`; `max_connections` at least 150 (PgBouncer uses at most 2 × (40 + 10) = 100, plus the standby, admin and maintenance connections).
- A database and a role, the role not an admin:

  ```sql
  CREATE ROLE gitdepo LOGIN PASSWORD '<password>';
  CREATE DATABASE gitdepo OWNER gitdepo ENCODING 'UTF8' LC_COLLATE 'en_US.utf8' LC_CTYPE 'en_US.utf8' TEMPLATE template0;
  ```

  Don't set `[database] SCHEMA`: transaction pooling can't keep it (see [PgBouncer](../high-availability.md#pgbouncer)).

**Azure Cache for Redis**

- Premium P1 (6 GB) with zone redundancy, or Standard C2 (2.5 GB, one replica, no zone redundancy) for a smaller budget; non-clustered, TLS only (port 6380), private endpoint, Redis 6 or later.
- The chart uses databases 0-3 (locks, queues, cache, sessions), so Azure Managed Redis (database 0 only) and a clustered cache don't work with it yet.
- `maxmemory-policy`: `noeviction` would refuse writes once full, any eviction policy can drop keys. The default `volatile-lru` evicts only keys with a TTL, and that is not only the cache and sessions: the global locks (`SET NX PX`), the cron tick claims and the shared once-a-minute/once-a-day claims of the audit log have TTLs too. An evicted lock lets a second instance run the same work at once (a merge, a repository move). Keep used memory far from `maxmemory`: size the cache so normal use stays under 50 %, and alert at 70 % (below). For a stronger guarantee, give `[global_lock]` its own small Redis with `noeviction` (`ha.redis.globalLockSecret`: a Secret with its `url`, in the same form as `gitdepo-redis`). Memory pressure from the cache then can't drop a lock.

**Storage accounts**

1. Repositories: a `FileStorage` (Premium) account, `Premium_ZRS`, NFS 4.1, secure transfer off (NFS needs it; traffic stays on the private endpoint), private endpoint in the AKS virtual network. One NFS share `repositories`, provisioned at 2 TiB: Premium shares get IOPS and throughput from the provisioned size (about 3,000 + 1 IOPS per GiB and 100 + 0.04 MiB/s per GiB), so size it for git traffic, not only for the data. The instances refuse to start on NFS without `hard`, `lookupcache=positive` and NFS 4.1 ([Git on NFS](../storage-layout.md#git-on-nfs)).
2. Blob: `StorageV2`, `Standard_ZRS` (or `GZRS`), shared key access off, blob soft delete and versioning on, private endpoint, container `gitdepo`.
3. Off-cluster backups (optional, recommended): `StorageV2` in another region or subscription, versioning and version-level immutability on the container `repo-bundles` ([Off-cluster copy](../backups.md#off-cluster-copy)).

**Workload identity**

A user-assigned managed identity with a federated credential for `system:serviceaccount:gitdepo:gitdepo`, given `Storage Blob Data Contributor` on the blob account (and the off-cluster account's role from backups.md). Put its client ID in `serviceAccount.annotations` of the values file. The Git pods run without a service account token or workload identity.

## Install

Copy the example, replace the `example.com` names, the account names and the client ID, and keep the file in your configuration repository.

1. **Namespace and Secrets.** The namespace is the release's alone: the Git pod controller's Role can read every Secret in it.

   ```sh
   kubectl create namespace gitdepo
   kubectl -n gitdepo create secret generic gitdepo-db --from-literal=password='<database password>'
   kubectl -n gitdepo create secret generic gitdepo-ha \
     --from-literal=SECRET_KEY="$(openssl rand -hex 32)" \
     --from-literal=JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')" \
     --from-literal=LFS_JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')"
   kubectl -n gitdepo create secret generic gitdepo-redis --from-literal=url='rediss://:<access key>@<name>.redis.cache.windows.net:6380'
   kubectl -n gitdepo create secret generic gitdepo-git-pods --from-literal=TOKEN_KEY="$(openssl rand -hex 32)"
   kubectl -n gitdepo create secret generic gitdepo-metrics --from-literal=token="$(openssl rand -hex 32)"
   ```

   Keep a copy of `gitdepo-ha` outside the cluster (a key vault): without `SECRET_KEY`, two-factor secrets, Actions secrets and mirror credentials can't be read again. Better still, sync all of them from Azure Key Vault (Secrets Store CSI driver or External Secrets) instead of `kubectl create`.

2. **PgBouncer certificate.** A namespace CA (a self-signed root, used only to sign), a CA Issuer and a certificate for the PgBouncer Service signed by it:

   ```yaml
   apiVersion: cert-manager.io/v1
   kind: Issuer
   metadata: {name: gitdepo-selfsigned, namespace: gitdepo}
   spec: {selfSigned: {}}
   ---
   apiVersion: cert-manager.io/v1
   kind: Certificate
   metadata: {name: gitdepo-ca, namespace: gitdepo}
   spec:
     isCA: true
     commonName: gitdepo-ca
     secretName: gitdepo-ca
     issuerRef: {name: gitdepo-selfsigned}
     duration: 87600h
     privateKey: {algorithm: ECDSA, size: 256}
   ---
   apiVersion: cert-manager.io/v1
   kind: Issuer
   metadata: {name: gitdepo-ca, namespace: gitdepo}
   spec: {ca: {secretName: gitdepo-ca}}
   ---
   apiVersion: cert-manager.io/v1
   kind: Certificate
   metadata: {name: gitdepo-pgbouncer, namespace: gitdepo}
   spec:
     secretName: gitdepo-pgbouncer-tls
     issuerRef: {name: gitdepo-ca}
     dnsNames: [gitdepo-pgbouncer.gitdepo.svc, gitdepo-pgbouncer.gitdepo.svc.cluster.local]
     duration: 2160h
     renewBefore: 720h
   ```

   The CA Issuer writes the CA into the leaf's Secret as `ca.crt`. The instances and search pods mount only that file and connect with `sslmode=verify-full`, so they check the certificate and the name `gitdepo-pgbouncer.gitdepo.svc`. PgBouncer reads its certificate (and `userlist.txt`) only at start: after cert-manager renews it, restart PgBouncer (`kubectl -n gitdepo rollout restart deploy/gitdepo-pgbouncer`) within the 30 days `renewBefore` leaves, or run a reloader that restarts the Deployments whose Secrets changed (the chart sets no annotations for one). The old certificate stays valid until it expires, and the CA doesn't change on renewal, so the instances don't need a restart. Renewing the CA itself (ten years here) means restarting PgBouncer and then the instances.

3. **Storage.**
   - The repositories volume: the PV and PVC `gitdepo-repositories` for the `repositories` share, from the second half of [`examples/storage-azurefile-nfs.yaml`](../../helm/gitdepo/examples/storage-azurefile-nfs.yaml) (set the account, resource group, share and `capacity` to the provisioned 2 TiB).
   - The Git pod volumes: the class `gitdepo-git-shares` from [`examples/storage-git-pods-azurefile-nfs.yaml`](../../helm/gitdepo/examples/storage-git-pods-azurefile-nfs.yaml), with the same account and share (`share: /<account>/repositories`). Each Git pod PVC is a sub-directory of that share, so it sees the instances' copy of the project.
   - The search pod disks, zone-redundant so a search pod can move to another zone:

     ```yaml
     apiVersion: storage.k8s.io/v1
     kind: StorageClass
     metadata: {name: gitdepo-managed-csi-premium-zrs}
     provisioner: disk.csi.azure.com
     parameters: {skuName: Premium_ZRS}
     reclaimPolicy: Delete
     volumeBindingMode: WaitForFirstConsumer
     allowVolumeExpansion: true
     ```

     The index can be rebuilt from the repositories, so `Delete` is fine here (never for the repositories).

4. **Check the values render**, then install (the admission policy is cluster-scoped: install as a cluster admin):

   ```sh
   helm template gitdepo ./helm/gitdepo -n gitdepo -f values-prod.yaml >/dev/null
   helm install gitdepo ./helm/gitdepo -n gitdepo -f values-prod.yaml
   kubectl -n gitdepo rollout status deploy/gitdepo-pgbouncer deploy/gitdepo sts/gitdepo-search
   ```

   The instances migrate the database at start (a minute or two on an empty one); readiness waits for it.

5. **Block the Git pod relay and `/metrics` at the ingress.** The chart's Ingress sends every path to the instances, `/api/git-pod/` and `/metrics` included. Add an Ingress that sends those prefixes to nothing (the longest prefix wins, so the controller answers 503); the scraper reaches `/metrics` on the pods directly:

   ```yaml
   apiVersion: networking.k8s.io/v1
   kind: Ingress
   metadata: {name: gitdepo-block-git-pod-relay, namespace: gitdepo}
   spec:
     ingressClassName: nginx
     rules:
       - host: git.example.com
         http:
           paths:
             - path: /api/git-pod
               pathType: Prefix
               backend: {service: {name: gitdepo-no-backend, port: {number: 80}}}
             - path: /metrics
               pathType: Prefix
               backend: {service: {name: gitdepo-no-backend, port: {number: 80}}}
   ```

   `gitdepo-no-backend` is a Service without a selector (and so without endpoints). Check from outside: `curl -s -o /dev/null -w '%{http_code}' https://git.example.com/api/git-pod/x` and `.../metrics` answer 503.

   The example's `networkPolicy` lets only the ingress controller's namespace (`ingress-nginx`; `app-routing-system` for the application routing add-on), `kube-system` (the metrics scraper) and the release's own pods reach the instances' HTTP port. Adjust `networkPolicy.httpFrom` to your controller's namespace before installing, or the site is unreachable. Everything else that calls the instances from inside the cluster is cut off too: add Actions runners running in the cluster and other in-cluster clients of `gitdepo-http` to `httpFrom`. Runners outside the cluster come through the ingress and need nothing. An ingress that isn't a pod (a `hostNetwork` controller, Application Gateway for Containers or AGIC) needs an `ipBlock` peer with its subnet. Check the scraper's labels (`rsName: ama-metrics` in the example) on your cluster; a peer for the whole of `kube-system` would let every pod there forge `X-Forwarded-For`.

6. **First administrator** (the install is locked by `SECRET_KEY`); the command prints the random password, which must be changed at the first sign-in:

   ```sh
   kubectl -n gitdepo exec -it deploy/gitdepo -- gitea admin user create --admin --username <name> --email <email> --random-password --must-change-password
   ```

7. **Smoke test:** sign in, create an organization, a project and a repository in it, push and clone over HTTP and SSH, open a pull request, search code. *Site administration → Storage* shows the project's share with its Git pod running.

## Sizing

The example is sized for about 2,000 users: a few hundred signed in at once, CI clones in bursts, roughly 1 TiB of repositories. Watch the signals below and grow the part that saturates, one step at a time.

| Part | Example | Grow when | How |
| --- | --- | --- | --- |
| Instances | 3 × 2-4 CPU, 4-8 GiB | CPU above 60 % at peak, `gitea_git_operations_refused_total` rising, p95 page time above 1 s | More replicas (`replicaCount`, one per zone or more), then bigger nodes; the git slots follow the CPU limit |
| PgBouncer | 2 pods × 40 (+10) server connections | `wait` in PgBouncer's per-minute `stats:` log line above 100 ms, `query_wait_timeout` errors | `poolSize` first (within the server's `max_connections`), then a bigger server; a third pod only for CPU |
| PostgreSQL | D4ds_v5, 512 GiB | CPU above 70 %, IOPS at the disk limit, `max_connections` reached | D8ds_v5 (a restart of the server: plan the window), more storage (more IOPS); read replicas aren't used by the chart |
| Redis | P1 6 GB | Used memory above 70 %, server load above 70 % | P2, or C3 for Standard |
| Repositories share | 2 TiB | Used above 70 %, or IOPS/throughput at the share's limit | Raise the provisioned size (no downtime; also raises IOPS) |
| Search pods | 2 × 100 GiB | Disk above 70 % | `size` first (the class allows expansion; resize the PVCs by hand, StatefulSet templates don't change), more `replicas` only with a reindex |
| Git pods | 2 to 4 pods per running share, 0 while idle | Wakes that time out, a share at `maxReplicas` | `gitPods.autoscale.maxReplicas`, `resources`; pin very busy projects warm |
| User pool | 3-9 × D8ds_v5 | Pending pods | The autoscaler adds nodes; raise its maximum |

Rules of thumb: about 1.5 CPU and 2 GiB of instance memory per 100 users active at once; PostgreSQL storage about 10 GiB per 1,000 users plus the audit log (one row per change and sign-in, kept for `audit.retention_days`); the code index about 3-3.5 times the source it holds.

## Upgrades

**gitdepo.** Read the release notes, then:

1. Take a database backup point (the flexible server keeps point-in-time restore; note the time) and check the last repository bundle run.
2. `helm upgrade gitdepo ./helm/gitdepo -n gitdepo -f values-prod.yaml --set image.tag=<new tag>`. The new instances migrate the database at start while the old ones keep serving; a migration that changes a table the old version reads can make those requests fail until the rollout ends, so upgrade in a quiet hour. If the release notes ask for downtime, scale to 0 first (`kubectl -n gitdepo scale deploy/gitdepo --replicas=0`).
3. The Git pods' image follows `image.tag`: the controller rolls each running share's Deployment (start the new pod, then stop the old). Idle shares get the new image when they wake.
4. Watch `kubectl -n gitdepo rollout status deploy/gitdepo`, the error rate and the log for `[E]` lines. To go back, `helm rollback` only if the release notes say the migrations are compatible; otherwise restore the database to the noted time.

**Chart values** (no image change) roll the instances the same way. A change of `ha.indexer.searchPods.replicas` moves repositories between search pods: run **Reindex all repositories** (*Site administration → Monitoring → Code search*) afterwards.

**PgBouncer.** A new `pgbouncer.image.tag` (tag and digest) rolls the pods one at a time; transactions in flight on a stopping pod finish first. After a database password change, update `gitdepo-db`, then restart PgBouncer and the instances.

**PostgreSQL.** Minor versions: Azure's maintenance window (a failover to the standby, seconds of errors; PgBouncer reconnects). Major versions: in-place major version upgrade of the flexible server in a maintenance window, with gitdepo scaled to 0 (`kubectl -n gitdepo scale deploy/gitdepo --replicas=0`; the search pods and PgBouncer can stay).

**AKS.** Control plane first (no effect on pods), then the node pools as below.

## Draining nodes and upgrading node pools

The budgets keep the service up while nodes are drained one at a time: instances `maxUnavailable: 1` with three or more (the example's three keep two; with two, `minAvailable: 1`), PgBouncer and search pods `maxUnavailable: 1`, Git pod shares with more than one pod `maxUnavailable: 1`.

1. Set the pool's surge: `az aks nodepool update -g <rg> --cluster-name <aks> -n gitdepo --max-surge 33%` (a new node per zone before an old one goes), and `--drain-timeout 30` minutes (long clones).
2. Upgrade one pool at a time: `az aks nodepool upgrade -g <rg> --cluster-name <aks> -n gitdepo --kubernetes-version <v>`.
3. For a single node by hand: `kubectl cordon <node>` then `kubectl drain <node> --ignore-daemonsets --delete-emptydir-data --timeout=30m`.

What users see:

- An instance stops after its endpoint is removed; SSH sessions and long HTTP clones on it are cut (clients retry). Web and API requests move to the others.
- A PgBouncer pod lets its transactions finish, then closes; requests in a transaction on it fail once.
- A search pod is away until its disk is attached elsewhere (a minute or two with ZRS disks): searches of its repositories return fewer results meanwhile.
- A share with one Git pod (`gitPods.minReplicas: 1`; the example has 2): git over HTTP for that project answers 503 "starting" until the new pod is ready (seconds to a minute; git shows the message). With two or more, the other pods take new requests. Pin a project warm if it can't take the wake after an idle time either.

A drain blocked for more than a few minutes is usually a budget that can't be met: `kubectl get pdb -n gitdepo` (`ALLOWED DISRUPTIONS 0`). Check that the other pods of that kind are ready instead of deleting the budget.

## Backups

- **Database:** the flexible server's automatic backups (35 days, point in time) and geo-redundant backup. Test a restore to a new server every quarter and record it.
- **Repositories:** repository bundles (`config.backups.ENABLED`, [backups.md](../backups.md)) to the blob account, plus the off-cluster copy in another region. Azure Files share snapshots of `repositories` (daily, kept 14 days, through Azure Backup for Azure Files) give a quick restore of the whole volume. Project snapshots (`PROJECT_SNAPSHOTS`) need `STORAGE_PROVIDER = azure`, which this example doesn't use yet.
- **Blob data:** soft delete, versioning and ZRS on the account; for another region, object replication to the off-cluster account.
- **Secrets:** `gitdepo-ha` and `gitdepo-git-pods` in a key vault. Without `SECRET_KEY` a restored database is of little use.
- **Order of a full restore:** database to a point in time, the repositories share from the snapshot just before it, then `gitdepo admin repo-bundle restore` for repositories changed after the snapshot; the blob account needs no restore unless it was lost.

## Monitoring and alerts

Scrape `http://<pod>:3000/metrics` with the bearer token from `gitdepo-metrics` (an Azure Monitor managed Prometheus `PodMonitor` on the `gitdepo` pods; `networkPolicy.httpFrom` must allow the scraper). `/metrics` answers only with the token, and the Ingress of install step 5 keeps it off the public host. Ship the logs with Container insights, or gitdepo's own log shipping and the audit log stream ([audit-log.md](../audit-log.md)).

| Alert | Condition | Severity |
| --- | --- | --- |
| Instances down | fewer than 2 ready `gitdepo` pods for 5 minutes | page |
| Health | `/api/healthz` from outside failing for 2 minutes | page |
| Git slots | `rate(gitea_git_operations_refused_total[10m]) > 0` | ticket; page if sustained 30 minutes |
| Audit writes | `increase(gitea_audit_write_errors_total[15m]) > 0` | page (compliance evidence) |
| PostgreSQL | CPU above 80 % for 15 minutes, storage above 80 %, connections above 80 % of `max_connections`, HA not healthy | ticket / page for storage above 90 % |
| PgBouncer | a pod not ready for 5 minutes; log lines `no more connections allowed` or `query_wait_timeout` | ticket |
| Redis | used memory above 80 %, server load above 80 %, connection errors | ticket; page above 90 % memory |
| Repositories share | used capacity above 80 %, throttled transactions (Azure Monitor `Transactions` with response type `SuccessWithThrottling`) | ticket |
| Git pods | git requests answered 503 "starting" (ingress logs) more than a few per hour, a share's Deployment with unavailable replicas for 10 minutes | ticket |
| Search pods | a pod not ready for 10 minutes, disk above 80 % | ticket |
| Backups | admin dashboard bundle failures; `repo.bundle.offcluster_copy_failed` in the audit log | ticket |
| Certificates | `certmanager_certificate_expiration_timestamp_seconds` within 14 days (ingress and PgBouncer) | ticket |
| Nodes | pending pods for 10 minutes, a zone with no ready `gitdepo` node | ticket / page |

## Troubleshooting

- **Instances not ready, log "database ... connection refused" or "server login has been failing".** PgBouncer can't log in to the server: check `kubectl -n gitdepo logs deploy/gitdepo-pgbouncer`. Typical causes: a wrong password in `gitdepo-db` (restart PgBouncer after fixing it, it reads the Secret only at start), `verify-full` against a server name that doesn't match the certificate (use the server's `*.postgres.database.azure.com` name, not an IP), or the server firewall/VNet.
- **"prepared statement "stmtcache_…" already exists" (or "does not exist").** PgBouncer runs without prepared statement support: check `max_prepared_statements` is above 0 and the image is PgBouncer 1.22 or later. As a stopgap set `database.name: gitdepo?default_query_exec_mode=exec` (pgx then sends unnamed statements, a parse per query). Session mode (`pgbouncer.poolMode: session`) also works, but only with `poolSize` at least the client connections per PgBouncer pod (3 instances × 40 + 2 search pods × 40 = 200 here, so not within the server's `max_connections`), or with `config.database.MAX_IDLE_CONNS` lowered and `CONN_MAX_IDLETIME` set ([PgBouncer](../high-availability.md#pgbouncer)).
- **Requests wait, then "query_wait_timeout".** The pools are full: a long transaction or a burst. The chart configures no PgBouncer admin user, so look at the server instead (`SELECT pid, state, xact_start, query FROM pg_stat_activity WHERE datname = 'gitdepo' ORDER BY xact_start`) and raise `poolSize` within `max_connections`.
- **The instances refuse to start: "repositories on NFS without hard / lookupcache=positive".** The PV's `mountOptions` are missing the required options; fix the PV (mount options apply at the next mount: restart the pods).
- **"refuses to start while ... local" (HA check).** A setting keeps state per instance ([Required settings](../high-availability.md#required-settings)); the log names it.
- **Git for a project answers 503 "This project's Git server is starting".** The share's Git pod isn't ready: `kubectl -n gitdepo get deploy,pods -l app.kubernetes.io/name=gitdepo-git-pod,gitdepo.io/share=p-<id>` and its events. A PVC stuck `Pending` means the class or csi-driver-nfs is wrong; a pod stuck in its mount check means the class lacks the NFS options; a pod refused by the admission policy shows the policy's message in the Deployment's events.
- **Code search misses repositories.** A search pod was down, or `replicas` changed without a reindex: run **Reindex all repositories** (*Site administration → Monitoring → Code search*).
- **Sessions lost or users signed out after a Redis failover.** Expected for a Standard cache (no persistence); use Premium with zone redundancy if that matters.
- **A drain hangs.** See [Draining nodes](#draining-nodes-and-upgrading-node-pools): find the budget at 0 and the pod that isn't ready.

## Not covered yet

- Per-organization storage accounts (`STORAGE_PROVIDER = azure`): the chart doesn't mount the organizations' shares on the instances yet, so this example keeps every project share as a sub-directory of one share.
- Azure Managed Redis (database 0 only) and clustered Redis.
- Git over SSH in Git pods, node selectors for Git pods.
