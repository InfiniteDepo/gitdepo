# gitdepo Helm chart

Installs gitdepo (rootless image) with a PersistentVolumeClaim for `/var/lib/gitea`: by default one instance (`Recreate`), or several active ones with `ha.enabled` (see [High availability](#high-availability)). The database is an external PostgreSQL server; there is no bundled one.

## Install

```sh
kubectl create namespace gitdepo
kubectl -n gitdepo create secret generic gitdepo-db --from-literal=password='<database password>'
# Optional but recommended: a fixed SECRET_KEY also locks the web installer.
kubectl -n gitdepo create secret generic gitdepo-secrets --from-literal=SECRET_KEY="$(openssl rand -hex 32)"

helm install gitdepo ./helm/gitdepo -n gitdepo \
  --set rootUrl=https://git.example.com/ \
  --set database.host=postgres.example.com:5432 \
  --set database.existingSecret=gitdepo-db \
  --set 'extraEnvFrom[0].secretRef.name=gitdepo-secrets'
```

`rootUrl`, `database.host` and `database.existingSecret` are required. Without `SECRET_KEY` the web installer opens at the URL; with it, create the first administrator as `NOTES.txt` shows (`gitea admin user create --admin ...`).

## Values

See [`values.yaml`](values.yaml). The main ones:

| Value | Meaning |
| --- | --- |
| `image.tag` | Image tag, default the chart's `appVersion` |
| `database.*` | PostgreSQL host, name, user, `sslMode`; the password comes from `existingSecret` / `secretKey` |
| `config.<section>.<KEY>` | Any `app.ini` setting, as `GITEA__SECTION__KEY` (dots in a section become `_0X2E_`) |
| `extraEnv`, `extraEnvFrom` | More variables, for secrets (`secretKeyRef`, `secretRef`); never put secrets in `config` |
| `persistence.*` | Size, `storageClassName`, `existingClaim` |
| `service.http`, `service.ssh` | `type` and `annotations`; SSH is a separate Service, off by default |
| `ingress.*` | `className`, `annotations`, `hosts`, `tls` |
| `serviceAccount.annotations` | Workload identity |
| `replicaCount`, `ha.*` | Several instances, see below |

SSH is served by gitdepo itself on container port 2222. Set `sshDomain` (and `sshPort` if the load balancer isn't on 22) so clone URLs are right.

## Per cloud

Example files: [`examples/values-aks.yaml`](examples/values-aks.yaml), [`values-eks.yaml`](examples/values-eks.yaml), [`values-gke.yaml`](examples/values-gke.yaml). Use them with `helm install ... -f examples/values-<cloud>.yaml`; replace the `example.com` names and IDs.

| | AKS | EKS | GKE |
| --- | --- | --- | --- |
| Storage class | `managed-csi-premium` (Azure Disk) | `gp3` (EBS CSI driver add-on) | `premium-rwo` (Persistent Disk) |
| Ingress | `nginx` (ingress-nginx) | `alb` (AWS Load Balancer Controller) | `gce` (needs `cloud.google.com/neg` on the HTTP Service) |
| SSH load balancer | Azure Load Balancer; `externalTrafficPolicy: Local` | NLB via the controller annotations | External TCP load balancer |
| PostgreSQL | Azure Database for PostgreSQL flexible server | Amazon RDS | Cloud SQL (private IP or Auth Proxy) |
| Workload identity | `azure.workload.identity/client-id` annotation and `azure.workload.identity/use` pod label | `eks.amazonaws.com/role-arn` (IRSA) | `iam.gke.io/gcp-service-account` |

Use `sslMode: require` (the default) or `verify-full` for managed PostgreSQL. A block-storage volume can attach to one node, which fits the single replica; `Recreate` makes sure the old pod lets go of it first. Several replicas need a `ReadWriteMany` volume instead (Azure Files NFS, EFS, Filestore).

## High availability

With `ha.enabled: true` the chart runs `replicaCount` (at least 2) active instances behind the Services ([docs/high-availability.md](../../docs/high-availability.md)). It renders:

- `[global_lock]`, queues and cache on Redis (databases 0, 1 and 2) and sessions too (database 3);
- the issue indexer on the database, and the code indexer on Elasticsearch when `ha.indexer.elasticsearchSecret` names a Secret with its `url`, on search pods (zoekt, a StatefulSet with an index volume per pod and no repository volume, two of them for blue/green rebuilds with `ha.indexer.searchPods.sets: 2`; they read the repositories through the instances' content port, Service `<release>-content`, which no Ingress routes to; see docs/code-search.md) with `ha.indexer.searchPods.enabled`, else off;
- storage on Azure Blob Storage (`ha.storage.type: azureblob`) or on the shared volume (`shared`, `[storage] SHARED = true`); the repositories are always on the volume, so it must be `ReadWriteMany` (`persistence.accessModes`, or an `existingClaim` that is);
- a PodDisruptionBudget (`minAvailable: 1`), rolling updates with `maxUnavailable: 0` and preferred pod anti-affinity across nodes (unless `affinity` is set);
- readiness on `/api/healthz` (database and cache), liveness on the HTTP port only, so a database or Redis outage takes the instances out of the Service without restarting them all.

Each instance writes its own `app.ini` (on an `emptyDir`), so `SECRET_KEY`, the JWT signing secret (`[oauth2] JWT_SECRET`, which signs package registry tokens and Actions runtime tokens and artifact links whatever the OAuth2 algorithm) and the LFS JWT secret, which a single instance generates and saves there, come from a Secret every instance shares:

```sh
kubectl -n gitdepo create secret generic gitdepo-ha \
  --from-literal=SECRET_KEY="$(openssl rand -hex 32)" \
  --from-literal=JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')" \
  --from-literal=LFS_JWT_SECRET="$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')"
# The Redis address, without a database number: the chart adds it.
kubectl -n gitdepo create secret generic gitdepo-redis --from-literal=url='rediss://:<password>@redis.example.com:6380'

helm install gitdepo ./helm/gitdepo -n gitdepo -f my-values.yaml \
  --set replicaCount=2 --set ha.enabled=true \
  --set ha.existingSecret=gitdepo-ha --set ha.redis.existingSecret=gitdepo-redis \
  --set 'persistence.accessModes={ReadWriteMany}' --set persistence.storageClassName=<RWX class>
```

**Converting an existing installation.** Don't generate new secrets: put the values from its `/var/lib/gitea/custom/conf/app.ini` (on the volume) into `gitdepo-ha`: `SECRET_KEY` from `[security]`, `JWT_SECRET` from `[oauth2]` and `LFS_JWT_SECRET` from `[server]`. A new `SECRET_KEY` makes every stored secret unreadable: two-factor secrets, Actions secrets and variables, mirror and migration credentials, webhook authorization headers. New JWT secrets only end the tokens already issued. With HA the instances don't read that `app.ini` any more, so move everything else it sets (by the installer or by hand) into `config` or `extraEnv` too.

`ha.redis.internal: true` adds a single Redis without a password or persistence to the release instead, for tests only. The chart refuses to render with fewer than 2 replicas, without the Secrets or Redis, with a `ReadWriteOnce` volume, or with `replicaCount` above 1 and `ha.enabled` off.

[`examples/values-aks.yaml`](examples/values-aks.yaml) is an HA example with Azure Blob Storage (workload identity) and Azure Cache for Redis. Its repositories volume is an Azure Files NFS share; create the class once from [`examples/storage-azurefile-nfs.yaml`](examples/storage-azurefile-nfs.yaml) (it also has a PersistentVolume for an existing share):

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: azurefile-csi-nfs
provisioner: file.csi.azure.com
parameters:
  protocol: nfs
  skuName: Premium_LRS
reclaimPolicy: Retain
allowVolumeExpansion: true
mountOptions: [nfsvers=4.1, hard, lookupcache=positive, nconnect=4, noresvport]
```

gitdepo checks the mount at start and refuses to run on NFS without `hard`, `lookupcache=positive` and NFS 4.1 or later (`config.repository.STORAGE_MOUNT_CHECK: warn` only logs it); see [Git on NFS](../../docs/storage-layout.md#git-on-nfs).

`contrib/ha/kind-smoke.sh` installs the chart with two replicas on a local [kind](https://kind.sigs.k8s.io/) cluster and checks clones and API calls while a pod is deleted and a node drained, and that scheduled tasks run once across the instances. It needs docker, kind, kubectl, helm, jq and openssl; `IMAGE=<tag>` uses an image you built instead of building one, `KEEP=1` keeps the cluster. `NFS=1` puts the volume on a real NFSv4.1 mount instead of a host directory: the kernel NFS server in a pod and csi-driver-nfs with a StorageClass that has the mount options above. It needs a rootful Docker (kind nodes of rootless Docker or Podman can't mount NFS) and the `nfsd`, `nfs` and `nfsv4` kernel modules loaded on the host.

## Project Git pods

`gitPods.enabled: true` runs git over HTTP of repositories in projects in one Git pod per project share, kept by a controller in the instances under a namespaced Role; `gitPods.admissionPolicy.enabled` adds an example ValidatingAdmissionPolicy, and `examples/storage-git-pods-azurefile-nfs.yaml` has StorageClasses for Azure Files NFS. Off by default. See [git-pods.md](../../docs/git-pods.md).

## Tests

`helm/gitdepo/tests/run.sh` lints the chart and compares `helm template` with HA off, HA on with a shared volume, the AKS example and Git pods on against the files in `tests/golden` (`--update` rewrites them; with HA off the output must not change), and checks that the invalid HA settings are refused.

## Upgrade and uninstall

`helm upgrade` with a new `image.tag` migrates the database on start. The PVC isn't removed by `helm uninstall` when you use `existingClaim`; otherwise delete it yourself to drop the data.
