# Repository storage layout

Every repository records where its git data is: a **share** (a storage volume) and a **folder** in it, in the `repository` table (`storage_share`, `storage_folder`). Every path to a repository (the git repository, its wiki, SSH, hooks, mirrors, archives, forks) is built from that record, never from the owner and repository names. This is the first part of per-project storage ([#651](https://github.com/InfiniteDepo/gitdepo/issues/651)).

| | Share | Folder | Path |
|---|---|---|---|
| legacy | `""` (the repository root, `[repository] ROOT`) | `<owner>/[<project>/]<name>.git`, lowercase | `ROOT/<owner>/[<project>/]<name>.git` |
| by-id, in a project | `p-<project id>` | `<repository id>.git` | `<shares root>/p-12/345.git` |
| by-id, an organization's repository outside projects | `o-<org id>-direct` | `<repository id>.git` | `<shares root>/o-3-direct/346.git` |
| by-id, a personal repository | `u-<user id>` | `<repository id>.git` | `<shares root>/u-2/347.git` |

The wiki is next to the repository: `<folder without .git>.wiki.git`, e.g. `345.wiki.git`.

## Choosing the layout

```ini
[repository]
; legacy (default) or by-id: where new repositories go
STORAGE_LAYOUT = by-id
; local (default) or azure (Azure Files, see below)
STORAGE_PROVIDER = local
; where the shares are: the local provider's directories, or the mount points of Azure Files shares
; default: ROOT/.shares, on the repository volume
STORAGE_SHARES_ROOT =
```

The layout only decides where a **new** repository goes. A repository keeps the location recorded for it, so switching the layout moves nothing, and an installation can hold repositories of both layouts. An upgrade records every existing repository at the place it already has (the legacy share and `<owner>/[<project>/]<name>.git`), so nothing moves either.

A recorded location that gitdepo never writes (a share other than lowercase letters, digits and dashes, or a folder that isn't a clean relative path ending in `.git`) is never used: the repository reads as missing and deleting it removes no files. A creation that fails after making its directory removes that directory again.

An adopted repository (Site administration → Unadopted repositories) is always recorded in the legacy layout, since its files are already there.

## Renames and moves

- **by-id:** renaming a repository, its owner (user or organization) or its project only changes the database; the data never moves. A transfer to another owner and a move into or out of a project keep the repository where it is too: its location stays recorded, so it keeps working from its old share. Moving them to the share of their new owner or project is a [move](#moving-a-repository-to-another-share). A project that moves to another organization keeps its `p-<project id>` share with the local provider, so its repositories stay where they are. A provider that places shares by organization (for example one storage account per organization) answers yes to `ProjectShareFollowsOwner`: the project then gets the share `p-<project id>-o<organization id>`, new repositories of the project go there at once, and every existing repository of the project (not trashed ones, nor legacy-layout ones) gets a move there, which waits for a slot (state *Waiting*), and takes one only once its target share is ready: while the provider still prepares it (a new Azure account takes minutes, and one held back by `ACCOUNT_LIMIT` may wait much longer), the project's moves stay waiting and other projects' moves get the slots. At most `[repository] STORAGE_PROJECT_MOVE_CONCURRENCY` (default 2) of these copy at once, and with `STORAGE_PROJECT_MOVE_BANDWIDTH` (bytes per second, e.g. `50MB`) none starts while the copies of the last hour exceed an hour of it, a rough cap that errs on the slow side (a move that ran into the last hour counts with everything it copied). They start after the project's move, after each one ends and from the cron task `repo_moves`; *Site administration → Storage → Moves* filtered by the project (`?project=<id>`, linked from the confirmation) shows their progress, and a waiting move can be cancelled like any other. A repository that leaves the project before its move copies (moved to the organization's root or another project, transferred, put in the trash), or whose project moved on meanwhile, has its move cancelled with the reason. The repositories keep working from their old share meanwhile.
- **legacy:** as before, the directories follow the names: a rename or transfer moves them on disk, and the recorded folder is updated in the same change.

## Moving a repository to another share

An administrator of a repository can move it to another share, e.g. to its project's share after a transfer, without taking it offline. Only by-id shares are targets (`p-<project id>`, `o-<org id>-direct`, `u-<user id>`); the share must belong to the repository's own owner (its organization, a project of it, or its user) and the doer must be allowed to create repositories there (a member of a team that may create repositories in that organization, or the user of a `u-` share). A site administrator may move a repository to any by-id share.

```sh
# API (202 Accepted, the move runs in the background)
POST /api/v1/repos/{owner}/{repo}/storage/moves      {"target_share": "p-12", "read_only": false}
GET  /api/v1/repos/{owner}/{repo}/storage/moves[/{id}]
POST /api/v1/repos/{owner}/{repo}/storage/moves/{id}/cancel
POST /api/v1/repos/{owner}/{repo}/storage/moves/{id}/rollback
# command line, on a server node (the server's cron task repo_moves picks the move up within a minute)
gitdepo admin repo-move start --repo org/project/api --to p-12 [--read-only]
gitdepo admin repo-move status --repo org/project/api [--id 7]
gitdepo admin repo-move cancel|rollback --repo org/project/api --id 7
```

A move is a row in `repo_move` that runs as a background job (`services/repomove`) and resumes after a crash or a restart from the state it was in (`queued`, `copying`, `cutover`; the cron task `repo_moves` queues the moves an instance left). Each move is recorded in the audit log: `repo.storage.move_started`, `repo.storage.cutover`, `repo.storage.move_finished`, `repo.storage.move_cancelled`, `repo.storage.move_failed`.

1. **Copy, without a lock.** The target is created (`git init --bare`, and the wiki if there is one) and filled with `git fetch --prune` of every ref from the source, until a fetch finds nothing new (at most 5 rounds). Users keep pushing and merging meanwhile: git objects never change once written.
2. **Cutover, under the repository's write lock.** Every change of git data holds the lock `repo_write_<repository ID>` shared (pushes over HTTP and SSH, merges, updates of pull requests, web and API edits, branch and tag changes, releases, wiki edits, mirror syncs, the merge queue, merge forward, git hook edits); the cutover takes it exclusively, together with `repo_working_<repository ID>`, so transfers and renames wait too. It waits at most 20 seconds for the running changes to finish; if they don't, it lets the waiting changes through, copies again and retries 10 seconds later (up to 30 times). Once held, it makes the source read-only, fetches once more, copies HEAD and the symbolic refs, `config`, `description`, `hooks`, `info` and `git-daemon-export-ok`, compares the ref lists of source and target (they must be identical) and runs `git fsck --connectivity-only` on the target. Then one transaction switches `storage_share` and `storage_folder`, and the changes that waited go on at the new location.
3. **Failure or cancel before the switch** leaves the source as it was (writable again) and deletes the partial target. A move can be cancelled while it is queued or copying, not during its cutover.
4. **The old copy is kept read-only** for `STORAGE_MOVE_RETENTION` (default 7 days), then the cron task `repo_moves` removes it; it removes the old copy of a repository deleted for good (not one in the trash) at its next run. A legacy old copy is set aside as `ROOT/.repo-moves/<move id>.git`, out of its owner's directory, just before the switch, and put back if the switch fails or the server stops before it commits. Within that time, a rollback is a move back into the kept copy: it is made writable, filled with what changed since, and switched to the same way. LFS objects, attachments and packages are not in the repository's share, so a move doesn't copy them.

A change that waits for a cutover longer than `[repository] STORAGE_MOVE_LOCK_TIMEOUT` (default 1 minute) is refused with `503 Service Unavailable`, `Retry-After: 10` and "This repository is switching storage, try again in a moment"; git shows the same text for a push over HTTP or SSH. Auto merges, the merge queue, mirror syncs and merge forward steps wait as long as it takes and are never dropped. Maintenance (`git gc`, the health check, the repack after narrowing a mirror's filter) skips a repository while it is being moved.

### Read-only during a move

A move started with `read_only` (CLI `--read-only`; the default is off) makes the repository refuse every change of its git data from its start until it ends (switched, failed or cancelled): pushes over HTTP and SSH, merges, web and API edits, branch and tag changes, including deletes. They are refused at once with `503 Service Unavailable`, `Retry-After: 60` and "This repository is read-only while it moves to another storage location, try again once the move has finished" (git shows it for a push). Comments, reviews, approvals, labels and settings are stored in the database only and keep working. Every repository page shows a banner and hides the merge, edit, restack and branch buttons and the deletes (files, branches, tags, releases, wiki pages, commit notes). Auto merges and the merge queue wait: they are left as they are while the move runs and looked at again as soon as it ends; a scheduled auto merge whose deadline passes meanwhile is kept until then too. The writers that don't answer a user wait as well: a mirror sync is skipped until its next turn, merge forward and the cleanup of stale merge queue build branches are retried later, and a push to a fork doesn't copy the new head of its pull requests into the repository; the move copies the heads of all open pull requests from forks when it ends, and checks them again (the push comment and review requests of such a push are not added). Since nothing changes meanwhile, the copy needs no catch-up rounds.

The refusal is checked in `repo_module.LockWrite` once the shared lock is held (`repo_model.IsReadOnlyForMove`), so it covers the same changes as the cutover's wait; `LockWriteWait` doesn't refuse, so the writers that take it (mirror sync, merge forward, the stale build branch cleanup, the copy of a fork's head) check `IsReadOnlyForMove` themselves once they hold it.

The lock is a shared/exclusive lock of `modules/globallock` (`RLock`/`WLock`, on Redis with `[global_lock] SERVICE_TYPE = redis`), so it holds across instances; an exclusive waiter stops new shared holders. A change that calls another one passes the context that holds the lock, and the hooks of a push are marked as holding it, so nested changes never wait for a cutover that waits for them.

### Following a move

A repository admin starts, follows, cancels and rolls back moves on the repository's **Settings → Storage** page (the same rules as the API: one move at a time, cancel while queued or copying, rollback while the old copy is kept). It shows the current location, the shares the admin may move it to (the owner's share, for the owner themselves; for an organization, to someone who may create repositories in it, its direct share and the share of each project they can see), and the latest moves with their state, the bytes copied so far (`bytes_copied`, also in the API, measured after each copy round; a round that can't be measured keeps the last value), and when they started, finished and how long the old copy is kept; the list refreshes every 5 seconds while a move runs. The error of a failed move can name paths of the server, so only site admins read it, on the page and in the API; anyone else gets "The move failed. A site administrator can see why." Site admins see the latest moves of every repository at **Site administration → Repository moves** (`/admin/storage/moves`).

While a move runs, every repository page shows signed-in users a banner ("moving", "switching" with a badge during the cutover, or the read-only text above), with a link to the progress page for admins. A push during a move that isn't read-only prints "This repository is moving to another storage location. A push or merge may pause for a few seconds while it switches over." (from post-receive, so a clone or fetch shows nothing).

## Providers

`modules/repostorage` defines a provider for shares: create a share, the path it is mounted at, and the bytes it holds. The legacy share is always the repository root and belongs to no provider.

- `local`: each share is a directory under `STORAGE_SHARES_ROOT`, created with the first repository that goes there. The default, `ROOT/.shares`, is on the same volume as the repositories (a user name can't start with a dot, so it can't collide with an owner's directory). A `STORAGE_SHARES_ROOT` that is the repository root, or inside it under a directory not starting with a dot, stops the server at start: renaming or deleting an owner of that name would move or remove every share. On Kubernetes (the Helm chart, kind) that is the `ReadWriteMany` persistence volume every instance mounts; set `config.repository.STORAGE_LAYOUT: by-id` to use it.

- `azure`: each share is an Azure Files NFS share, see [Azure Files](#azure-files). The share is mounted at `<STORAGE_SHARES_ROOT>/<share>` (for example `/mnt/shares/p-12`); mounting the shares into the pods is not part of gitdepo yet, only the convention. Mount tooling must cover every share name gitdepo uses, including `p-<project id>-o<org id>`, the share a project gets when it moves to another organization (see [Azure Files](#azure-files)): a repository whose share isn't mounted can't be read or moved there.

## Azure Files

With `STORAGE_PROVIDER = azure`, gitdepo creates the Azure resources a share needs, in the background, with the first repository that goes there (see the storage layout of [#651](https://github.com/InfiniteDepo/gitdepo/issues/651)):

| Azure | Created | Name |
|---|---|---|
| Storage account (premium FileStorage, NFS) | one per organization, with its first repository; one for every user's personal repositories | `gd<install id><org id><random>`, `gd<install id>users<random>`: 4 to 6 random letters and digits (as many as fit in 24 characters), chosen once and stored in `azure_storage_account`, so nobody can take the name in advance; the organization's ID (never its name) in the tag `gitdepo-owner-id` |
| Private endpoint (`file`) | one per account it creates | `pe-<account>`, tagged `gitdepo-install` |
| Private DNS A record | one per account it creates, in the `privatelink.file.core.windows.net` zone | `<account>` |
| File share (NFS, no root squash) | one per share: project, organization's repositories outside projects, user; a project moved to another organization gets a new share in that organization's account, and its repositories are moved there (with `ACCOUNT_PER_ORG` only, see below) | `p-<project id>`, `o-<org id>-direct`, `u-<user id>`; `p-<project id>-o<org id>` after a move to that organization |

Every account is created with `Premium_ZRS` (or `Premium_LRS`), public network access disabled, shared-key access disabled, minimum TLS 1.2, blob public access disabled and the network rules denying by default; it is reachable only through its private endpoint. Secure transfer (HTTPS only) is off on the account because Azure Files refuses NFS shares otherwise: NFS 4.1 has no encryption in transit. The account is still closed to everything but its private endpoint: public network access is off, the network rules deny by default and shared-key access is off, so NFS traffic only travels inside the virtual network. An account of the same name that doesn't carry this installation's `gitdepo-install` tag, or that has other settings (kind, SKU, public network access, shared-key access, blob public access, minimum TLS, network rules not denying by default), is never used: the preparation stops with an error. The same holds for a private endpoint `pe-<account>` without the tag, connected to anything but the account's `file` service, or whose connection is not `Approved`, and for a share without the metadata `gitdepoinstall=<install id>`. In a pool account, which several installations may share, a share is named `<install id>-<share>` (for example `prod-p-12`); it is still mounted at `<STORAGE_SHARES_ROOT>/<share>`.

**Until a share is ready, creating a repository in it answers with a retryable refusal:** `503 Service Unavailable` with `Retry-After: 30` and "Storage for this repository is being prepared, try again in a minute" on the web and the API, the same text in git's output for a push that creates a repository, and the SSH equivalent. A new organization's first repository usually waits 1 to 3 minutes (the account, its endpoint and DNS record); a new project's first repository a few seconds (the share). A push that creates a repository in the pusher's own namespace is checked when git first asks for the references, so git shows the message before it sends anything; elsewhere the refusal comes with the push. A [move](#moving-a-repository-to-another-share) to a share that isn't ready waits and goes on once it is.

The preparation runs one step at a time: account, private endpoint, DNS record, share. Each step is recorded in the database (`azure_storage_account`, `azure_storage_share`) once Azure says it succeeded, so a preparation interrupted by a crash, a restart or an Azure error goes on from there; the cron task `azure_storage_provision` (every minute) resumes them. Each step first reads what exists in Azure, so a resource created just before a crash is not created again. gitdepo follows Azure's long-running operations (202 and `Azure-AsyncOperation`/`Location` polling), retries 429 and 5xx answers after their `Retry-After`, and treats an "already exists" conflict as success once it has read the resource back. A preparation started by a repository creation takes at most 30 minutes, and the cron task gives each share at most 5 minutes per run, so one stuck share doesn't hold up the others; the next run continues it.

A failed try is recorded on the share (`azure_storage_share`: `attempts`, `last_error`, `next_attempt`), and the share is not tried again before its next try is due: 1 minute after the first failure, doubling up to an hour; a new repository in it is refused meanwhile without starting a try. After 5 failed tries, or at once for an error that trying again won't fix by itself (an Azure policy or permission refusal, a name taken, a resource of someone else, missing settings), one administrator notice (Site administration → System notices) names the share and the error. A share whose project or owner was deleted before it was ready is marked abandoned and never tried again. Site administration → Storage lists the shares that are not ready with their state, failed tries, next try and last error.

Every Azure change is recorded in the audit log (category Administration): `admin.azure_storage.account_created`, `admin.azure_storage.endpoint_created`, `admin.azure_storage.dns_record_created`, `admin.azure_storage.share_created`, next to Azure's own activity log.

**gitdepo never deletes anything in Azure but its own project snapshots.** Its HTTP client refuses every `DELETE` before it is sent, except one naming a single share snapshot (`x-ms-snapshot`). Deleting an organization or a project leaves its account and shares; an administrator removes them, but only once nothing uses them any more: a repository transferred to another owner keeps its share (and so the old owner's account), and a [move](#moving-a-repository-to-another-share) keeps its old copy for a while. This lists the shares of an account that are still in use (replace `gdprod3abcd` with the account's name); delete the account (its private endpoint `pe-<account>` and DNS record `<account>` with it) only when it lists nothing, and delete its row in `azure_storage_account` and its shares' rows in `azure_storage_share` afterwards:

```sql
SELECT s.share FROM azure_storage_share s
WHERE s.account = 'gdprod3abcd'
  AND (EXISTS (SELECT 1 FROM repository r WHERE r.storage_share = s.share)
    OR EXISTS (SELECT 1 FROM repo_move m WHERE (m.target_share = s.share AND m.state NOT IN ('done', 'failed', 'cancelled'))
                                         OR (m.source_share = s.share AND m.retain_until > 0)));
```

Repositories in the trash still have their row in `repository`, so their shares count as in use until they are purged.

**A project moved to another organization leaves its old share behind.** With `ACCOUNT_PER_ORG`, the project gets a share in the new organization's account (`p-<project id>-o<org id>`) and its repositories are copied there in the background (see [moving a repository](#moving-a-repository-to-another-share)); the old share stays, empty once the moves' old copies are removed after `STORAGE_MOVE_RETENTION`. Premium file shares are billed by provisioned size, not by use, so each such share keeps costing its full quota. Site administration → Storage lists them as unused (no project has the share any more and no repository is on it) with their provisioned size and the date until which old copies are kept on them; delete each in Azure once that date has passed, then its row in `azure_storage_share`. A deleted project's share is listed the same way.

In pool-only mode (`ACCOUNT_PER_ORG = false`) a moved project keeps its share: every share is in the pool whatever its organization, so a copy would gain nothing. The same holds after switching from per-organization accounts to the pool: a project moved later stays in its old organization's account, which then has to stay until that project's repositories leave it.

### Settings

```ini
[repository]
STORAGE_LAYOUT = by-id
STORAGE_PROVIDER = azure
STORAGE_SHARES_ROOT = /mnt/shares

[repository.azure]
SUBSCRIPTION_ID = 00000000-0000-0000-0000-000000000000
; the resource group of this installation, created by the operator
RESOURCE_GROUP = gitdepo-prod
LOCATION = eastus2
; 1 to 10 lowercase letters and digits, starting and ending with a letter: account names are
; gd<install id><org id><4 to 6 random characters> (at most 24), so a short install ID leaves room for larger
; organization IDs (with 10 characters, IDs up to 8 digits). Pool shares are named <install id>-<share>
INSTALL_ID = prod
; true (default): one storage account per organization, one for personal repositories.
; false: every share goes to the POOL_ACCOUNTS (the one holding the fewest shares), accounts the operator created
; with their own private endpoints and DNS records; gitdepo only creates shares in them, never an endpoint or record.
; With ACCOUNT_PER_ORG, POOL_ACCOUNTS (if set) take the shares of owners whose account would be new once
; ACCOUNT_LIMIT is reached
ACCOUNT_PER_ORG = true
POOL_ACCOUNTS =
; storage accounts gitdepo may create: an administrator notice (Site administration -> System notices) and a
; warning in the log for each new account from 80%. At 100% no new account is created and one notice says so (again
; only after the limit was raised and reached anew): new organizations go to POOL_ACCOUNTS if set, else they wait. Azure's default is 250 per region and subscription.
ACCOUNT_LIMIT = 250
; Premium_ZRS (default) or Premium_LRS
SKU = Premium_ZRS
; provisioned size of a new share, in GiB: 100 (the minimum of these SKUs) to 102400
SHARE_QUOTA_GIB = 100
; required with ACCOUNT_PER_ORG: the subnet of the private endpoints, and the privatelink.file.core.windows.net zone
PRIVATE_ENDPOINT_SUBNET_ID = /subscriptions/.../resourceGroups/network/providers/Microsoft.Network/virtualNetworks/aks/subnets/storage-endpoints
PRIVATE_DNS_ZONE_ID = /subscriptions/.../resourceGroups/network/providers/Microsoft.Network/privateDnsZones/privatelink.file.core.windows.net
; Azure Resource Manager; empty is the public cloud (https://management.azure.com)
RESOURCE_MANAGER_ENDPOINT =
; how often a long-running Azure operation is polled when Azure doesn't say (at least 1s)
POLL_INTERVAL = 10s
; where a mounted share shows its snapshots, for project snapshot restores (see docs/backups.md)
SNAPSHOT_DIR = .snapshot
```

An invalid or missing setting stops the server at start.

### Identity and rights

gitdepo authenticates with the pods' **workload identity** (`azidentity`'s default credential: `AZURE_CLIENT_ID`, `AZURE_TENANT_ID` and `AZURE_FEDERATED_TOKEN_FILE`, set by the AKS workload identity webhook); no key is ever stored. Give the identity a custom role, scoped to the installation's resource group and to the resource group of the virtual network and DNS zone (often another one, shared with the cluster's network), with no delete action:

```json
{
  "Name": "gitdepo storage provisioner",
  "Actions": [
    "Microsoft.Storage/storageAccounts/read",
    "Microsoft.Storage/storageAccounts/write",
    "Microsoft.Storage/storageAccounts/fileServices/read",
    "Microsoft.Storage/storageAccounts/fileServices/shares/read",
    "Microsoft.Storage/storageAccounts/fileServices/shares/write",
    "Microsoft.Storage/locations/asyncoperations/read",
    "Microsoft.Storage/storageAccounts/PrivateEndpointConnectionsApproval/action",
    "Microsoft.Network/privateEndpoints/read",
    "Microsoft.Network/privateEndpoints/write",
    "Microsoft.Network/locations/operations/read",
    "Microsoft.Network/virtualNetworks/subnets/join/action",
    "Microsoft.Network/privateDnsZones/read",
    "Microsoft.Network/privateDnsZones/A/read",
    "Microsoft.Network/privateDnsZones/A/write"
  ],
  "NotActions": [],
  "AssignableScopes": ["/subscriptions/<subscription>/resourceGroups/gitdepo-prod", "/subscriptions/<subscription>/resourceGroups/network"]
}
```

[Project snapshots](backups.md#project-snapshots) need `Microsoft.Storage/storageAccounts/fileServices/shares/delete` as well, for their retention: the only `DELETE` gitdepo sends, for one share snapshot at a time.

Recommended guardrails on the resource group: an Azure Policy that allows only `FileStorage` accounts with `Premium_ZRS`, the configured region, public network access and shared-key access disabled and minimum TLS 1.2; and a `CanNotDelete` lock. The Helm example [`values-aks.yaml`](../helm/gitdepo/examples/values-aks.yaml) has the settings.

## Git on NFS

Several instances share the repositories on an NFS volume (Azure Files NFS on AKS, see `helm/gitdepo/examples/storage-azurefile-nfs.yaml`). Git is safe there only with these mount options:

- `hard`: a `soft` (or `softerr`) mount returns an error when the server doesn't answer in time, in the middle of writing an object, a pack or a ref, and leaves it corrupt;
- `lookupcache=positive` (or `none`): with the default `all`, a client caches "no such file" answers, so an instance can miss a ref, a lock file or an object another instance just wrote;
- NFS 4.1 or later (`nfsvers=4.1`): sessions give exactly-once replies, so a create or rename the client sends again after a lost reply isn't applied twice.

At start, each instance reads `/proc/self/mountinfo` and checks the mount of the repository root, of the shares root and of every mount inside them. If one is NFS without these options, the server refuses to start and names the mount and the missing options:

```ini
[repository]
; refuse (default) stops the server; warn only logs the same message
STORAGE_MOUNT_CHECK = refuse
```

Mount options apply when a volume is mounted: after changing a StorageClass or PersistentVolume, restart the pods. Other systems than Linux have no mountinfo and aren't checked. `contrib/ha/kind-smoke.sh` with `NFS=1` runs the multi-instance smoke test on a real NFSv4.1 mount (the kernel NFS server and csi-driver-nfs in kind) with these options.

## Backups

`gitdepo dump` includes the repository root, and with it the default shares root. A `STORAGE_SHARES_ROOT` outside the repository root is dumped as `repo-shares` next to `repos`.
