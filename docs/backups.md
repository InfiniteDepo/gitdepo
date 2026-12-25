# Repository backups (bundles) and project snapshots

gitdepo can keep a per-repository backup as git bundles, restorable for one repository without restoring the volume or the database, and snapshots of whole projects on Azure Files (#652).

## What is written

With `[backups] ENABLED = true`, the cron task `repo_bundles` checks every hour which repositories are due:

- a **full bundle** of every branch and tag once the repository's chain is `FULL_INTERVAL` old (default a week), which starts a new chain;
- an **incremental bundle** once the last bundle is `INCREMENTAL_INTERVAL` old (default a day) and a branch or tag changed since: the objects since the previous bundle's tips, which it names as prerequisites. When nothing new was written (a branch created at a known commit, a branch deleted), only the new tips are recorded.

Each bundle is a row in `repo_bundle` with its checksum (SHA-256), size and the tips of every branch and tag at that point; the rows outlive the repository, so a deleted repository can be restored. Bundles go to the `backups` storage (`[backups] STORAGE_TYPE`, local, `minio` or `azureblob`, like `[repo-archive]`). With several instances, use a storage every instance reaches.

A repository with an active storage move (`repo_moves`) is skipped and written by the next hourly run once the move ended. Repositories in the trash are backed up too; empty ones and ones being migrated are not.

Retention: a chain is deleted, files first, once none of its bundles is younger than `RETENTION_WEEKS` (default 4) and a newer chain replaced it, or the repository is gone. The newest chain of a live repository is always kept.

Not in the bundles: LFS objects, the wiki, pull request refs, issues, pull requests and settings.

## Restore

`gitdepo admin repo-bundle list --repo-id N` lists the bundles. `gitdepo admin repo-bundle restore --repo-id N --doer <admin> --owner <owner> --name <name> [--bundle ID | --at 2026-03-04]` (or `POST /api/v1/admin/repo-bundles/restore`, site admins) restores the branches and tags of a point: the given bundle, or the newest one written at or before `--at` (a date is the end of that day, UTC), or else the newest one.

Every bundle of the chain is downloaded and checked first, its checksum and then `git bundle verify`, and applied to a temporary repository; a corrupt chain changes nothing. The target is created (private) if it doesn't exist; an existing one must have no branches or tags, unless `--force` (`force`), which replaces them (and removes the ones the backup doesn't have). Without force the refs are written in one atomic fetch that never replaces a ref pushed meanwhile. A mirror, an archived repository and one that isn't ready are refused, and so is every restore in read-only maintenance mode. A forced restore leaves the merge state of open pull requests to their next check. The restore is recorded in the audit log as `repo.repository.restored_from_bundle`; a command line restore names its `--doer` (`data.task`).

## Off-cluster copy

Off by default. With `[backups_offcluster] ENABLED = true`, every bundle file written to the `[backups]` storage is also copied to a separate Azure Blob container. Put it in another storage account than the bundles, ideally in another subscription or region, so losing the cluster, its storage account or its credentials doesn't take the copies with it.

```ini
[backups_offcluster]
ENABLED = true
; weeks a copy is kept, counted from when its bundle was written (default 13)
RETENTION_WEEKS = 13

[storage.backups_offcluster]
STORAGE_TYPE = azureblob
AZURE_BLOB_ENDPOINT = https://<account>.blob.core.windows.net/
AZURE_BLOB_CONTAINER = repo-bundles
```

- **Sign-in:** workload identity, else managed identity, and nothing else: unlike the other Azure Blob storages, this one never signs in with a client secret, certificate or password from the environment (`AZURE_CLIENT_SECRET` and friends) or a cached Azure CLI token. gitdepo refuses to start with `AZURE_BLOB_ACCOUNT_KEY` in this storage, also one inherited from `[storage]`, with a query (a SAS token) in `AZURE_BLOB_ENDPOINT`, with another storage type, or with the endpoint of the `[backups]` storage. The identity needs to read and write blobs of the container (`Storage Blob Data Contributor`), and to set blob immutability policies when the container's default policy is shorter than the copies' retention (see below; check the role in Azure's documentation, `Storage Blob Data Owner` is the usual one). Without the policy permission every copy fails, visibly.
- **Versioning and immutability:** turn on blob versioning on the account and version-level immutability on the container. gitdepo checks at start that the container has version-level immutability, which Azure allows only with versioning on, and refuses to start without it. Versioning itself and the container's default policy can't be read without the management API, so they aren't checked. `ALLOW_MUTABLE_CONTAINER = true` turns the refusal into a warning, for test servers such as Azurite only.
- **Retention policy:** after a copy, gitdepo reads the blob's time-based retention. When it ends before the copy's retention (`RETENTION_WEEKS` from the bundle's date), gitdepo sets an unlocked policy on the blob version until then; a longer one, such as a container default, is left alone. A retention that has already ended (an old bundle copied when the feature is turned on) sets no policy. Lock the container's default policy in Azure if the copies must hold even against an account administrator.
- **Copies:** a new bundle goes to the queue `repo_bundle_offcluster`. One instance copies it at a time (global lock `repo_bundle_offcluster_<id>`; a busy one is retried by the queue). The file is checked against its checksum before it is sent and while it is sent. A failed copy doesn't fail the local export: the row keeps the failure (`off_cluster_attempts`, and in `off_cluster_error` a reason code: `local`, `upload`, `checksum` or `retention`; the error itself, which names the account and the path, goes to the server log only), the admin dashboard lists it, the audit log records `repo.bundle.offcluster_copy_failed`, and every hourly run of `repo_bundles` queues it again, the bundles with the fewest failed attempts first. `GET /api/v1/admin/repo-bundles` shows each bundle's copy state.
- **Retention:** past `[backups] RETENTION_WEEKS`, a chain's local files are deleted only once every file of the chain is copied; until then they stay, and the run logs a warning. The rows stay (`local_gone`) for the copies. A chain's copies, and then its rows, are deleted once its newest bundle is older than `[backups_offcluster] RETENTION_WEEKS` and every copy's retention policy has ended, never before. With versioning, Azure keeps the deleted versions until the account's lifecycle policy removes them. Rows of chains whose local files are gone stay if the copy is turned off later.
- **Object purge:** a purge with `drop_export_chains` also deletes the off-cluster copy of each bundle, with every earlier blob version. A copy that its immutability policy still holds can't be deleted: its bundle and the older ones lose their local files but keep their rows, and the purge reports itself not complete with the date the policy ends; run it again after that date. The same happens, without a date, while bundles have copies but `[backups_offcluster]` is off. Until then a restore can still read the held copies, which predate the purge.
- **Restore:** when a bundle's local file is gone, a restore reads its copy instead and checks it like a local file: size, checksum, then `git bundle verify`, all before the target is touched.

The tests run against Azurite (`TEST_AZURITE_URL`, see CLAUDE.md), which has no immutability, plus a fake blob service for the retention policy; there are no calls to real Azure.

## Project snapshots

Off by default, since Azure bills snapshot storage. With `[repository] STORAGE_PROVIDER = azure`, the `by-id` layout (a project's repositories live on its share `p-<project id>`, see [storage layout](storage-layout.md)) and:

```ini
[backups]
PROJECT_SNAPSHOTS = true
; how often a project's share is snapshotted (at least 1h)
PROJECT_SNAPSHOT_INTERVAL = 24h
; days a snapshot is kept
PROJECT_SNAPSHOT_RETENTION_DAYS = 14
```

the cron task `project_snapshots` (every hour) takes an Azure Files share snapshot of every project whose last one is `PROJECT_SNAPSHOT_INTERVAL` old and that has repositories on its share. Each is a row in `project_snapshot` with the share, Azure's snapshot time and the repositories it holds (ID, name, folder, object format, default branch); repositories of the project still on the legacy layout are not in it. The snapshot is crash-consistent: pushes go on while Azure takes it, and git writes objects before the refs that name them; a restore checks every repository with `git fsck --connectivity-only` first. Each snapshot is recorded in the audit log (`org.project.snapshot_created`).

**Snapshots with writes paused.** A crash-consistent snapshot holds each repository as a crash would leave it, but repositories that change together (a push to one, then another) may be at different points. To get all repositories of the project at one consistent point:

```ini
[backups]
; how long a scheduled snapshot waits to pause the writes of the project's repositories (0, the default: don't pause)
PROJECT_SNAPSHOT_WRITE_PAUSE = 5s
; how long the writes stay paused at most once the first lock is taken (default 30s, at most 5m)
PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD = 30s
```

Before the snapshot call, gitdepo takes the write lock of every repository on the share exclusively, in ascending ID order, the lock storage moves and restores use. It waits at most `PROJECT_SNAPSHOT_WRITE_PAUSE` (at most 1m) for the changes that are running (a push, a merge, a web edit) to end, reads the project's repositories again once it holds the locks (a repository that moved onto or off the share meanwhile makes it take them again, once), holds the locks across the snapshot call only, and releases them as soon as it returns, or `PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD` after the first lock was taken, whichever comes first. So no repository's writes wait longer than `PROJECT_SNAPSHOT_WRITE_PAUSE` + `PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD`. Meanwhile every change of git data in the project waits: a push or merge goes on once the pause ends, or is refused with the usual "switching storage" answer (HTTP 503 with `Retry-After`) when it waited longer than `[repository] STORAGE_MOVE_LOCK_TIMEOUT`. gitdepo refuses to start when `PROJECT_SNAPSHOT_WRITE_PAUSE` + `PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD` isn't shorter than that timeout (and `take --pause-writes` refuses then), so a pause only delays pushes, for the second or two a snapshot takes. Reads (clones, fetches, pages) are not paused.

If a repository keeps changing past the wait, or the locks can't be taken (the lock service fails, the repositories keep changing), every lock taken is released at once. The schedule then takes a crash-consistent snapshot, so it never misses one for a pause (logged as a warning); `project-snapshot take --pause-writes` refuses instead and takes none, since it was asked for a consistent one (it waits `PROJECT_SNAPSHOT_WRITE_PAUSE`, 5s when that is off). If the snapshot call outlasts `PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD` (or a lock is lost), the writes go on at that point and the snapshot is recorded as crash-consistent. The row says which kind was taken (`writes_paused`, shown by `project-snapshot list` and `take` as "writes paused"), and so does the audit entry (`writes_paused`, and `pause`: `off`, `paused`, `busy` or `expired`). A secret purge that holds a repository's write lock while it waits for the share makes the pause time out, so that snapshot is crash-consistent.

Retention: a snapshot older than `PROJECT_SNAPSHOT_RETENTION_DAYS` is deleted in Azure, then its row (`org.project.snapshot_deleted`, reason `retention`), except the newest snapshot of a live project, which stays as its last recovery point. A deleted project's snapshots stay until their retention ends, so the project can be restored into a new one meanwhile. gitdepo refuses to start when `PROJECT_SNAPSHOT_RETENTION_DAYS` / `PROJECT_SNAPSHOT_INTERVAL` keeps more than 180 snapshots per share, and takes none, scheduled or manual, while the share already has 180 (its own and others), which leaves 20 of Azure's limit for the operator's own. Snapshots taken in Azure by someone else are never deleted by gitdepo.

`gitdepo admin project-snapshot list --project-id N` lists a project's snapshots; `take --project-id N --doer <admin> [--pause-writes]` takes one now and `delete --id N --doer <admin>` deletes one (audited, reason `manual`). Read-only maintenance mode refuses both and the schedule skips its runs.

**Other providers (a local volume, EFS):** gitdepo takes no snapshots there: AWS Backup and volume snapshots cover the whole file system, not a project. The project's repositories are backed up by their [bundles](#what-is-written) and restored one by one with `gitdepo admin repo-bundle restore`; `project-snapshot take` and `restore` say so and change nothing.

### Restore a project from a snapshot

```
gitdepo admin project-snapshot restore --id <snapshot> --doer <admin> [--new-project <name>] [--wikis] [--dry-run]
```

Or from **Site administration → Project snapshots** (`/admin/storage/snapshots/<project id>`), or the admin API: `GET /api/v1/admin/projects/{id}/snapshots` lists a project's snapshots, `POST` there takes one, `POST /api/v1/admin/projects/{id}/snapshots/{snapshot}/restore` (`new_project`, `dry_run`) starts a restore and answers `202` with its run, and `GET /api/v1/admin/projects/{id}/restores[/{run}]` shows the runs with their status (`running`, `done`, `failed`) and report. Both are for site administrators only and refused in read-only maintenance mode. A restore started there runs in the background; the page shows its progress, repository by repository, and refreshes while it runs. A run that an instance stopped in the middle of shows as `failed` (`interrupted`) once the next one of the project starts.

**One at a time:** one restore (or dry run) of a project's snapshots runs at a time, from every entry point (global lock `project_restore_<project id>`); another one is refused (`409` in the API) until it ended.

**Dry run** (`--dry-run`, `dry_run`, the page's *Preview*): runs every check a restore runs, the `git fsck` of every copy (repository and wiki) included, and reports what the restore would do with each repository and why it would skip one, with the number of pull request refs it would bring back and, only when wikis are asked for, the wikis. It changes nothing: no project, share or repository is created and nothing is recorded in the audit log. What it doesn't check: whether the new project's share is ready (a new share on Azure Files takes minutes to prepare, and the restore is then refused until it is; preparing it is a write, so the dry run doesn't start it), whether the repositories' write locks are free (a restore waits for running pushes and merges, and is refused after `[repository] STORAGE_MOVE_LOCK_TIMEOUT`), and anything that changes after it started (a push, a move, a purge). A restore run right after it gives the same report unless one of these got in the way: every check runs again in the restore, under the write locks.

Every repository of the snapshot is checked first (`git fsck --connectivity-only` of its copy in the snapshot, read at `<share>/<SNAPSHOT_DIR>/@GMT-<snapshot time>` on the share's mount); a damaged one changes nothing. Then:

- **In place** (the default): a repository still in the project gets the branches and tags it had in the snapshot (forced: later branches and tags are removed); one deleted since the snapshot is created again under its name, private, with a new ID; one added since is left as it is; one that is in the trash, is a mirror, archived, not ready, or whose name is taken now (for example by an earlier restore) is skipped.
- **In both modes** a repository that left the project since the snapshot is skipped (reason `moved to <project>`, or `moved` for another organization): its live copy is elsewhere; restore that repository from its bundles if needed.
- **Into a new project** (`--new-project`): a project of that name is created in the snapshot's organization and every repository of the snapshot is created there under its name, except one that is now in the trash or a mirror; one archived now is created archived. An existing project of that name is refused, unless an earlier restore of this snapshot created it and it is still empty. A new project's share is prepared by Azure first: the restore answers "being prepared" without creating repositories; run it again with the same name a minute later.

The repositories being restored are read-only for the whole restore: their write locks are held exclusively, so a push or merge waits and is refused after `[repository] STORAGE_MOVE_LOCK_TIMEOUT`, and a restore waits at most that long for the changes running in them. Branch and tag rows and releases follow the restored refs. The restore is recorded before it changes anything (`org.project.restored_from_snapshot`), and each repository as `repo.repository.restored_from_snapshot`. Read-only maintenance mode refuses it. Into a new project, the write lock of each repository it copies is held shared instead, so a secret purge of one waits for the restore, or the restore for the purge. Every check runs again once the write locks are held, so a purge, move or delete that ran meanwhile is seen, and a copy into a new project is checked once more after it was filled and deleted if a purge of its source was recorded meanwhile. Read-only maintenance switched on during a run stops it before the next repository; the report shows how far it got. **Wikis** (`--wikis`, `wikis`, the page's *Restore wikis too*; off by default): a secret purge doesn't cover wikis (see [removing rewritten objects](backup-pull-requests-and-purge.md#removing-rewritten-objects)), so a wiki restored from a snapshot can bring back wiki history removed since; restore wikis only when that is wanted. With the option, a repository's wiki comes back with it from its copy in the snapshot (`<folder>.wiki.git` on the share), checked like the repository (inside the snapshot, no alternates, `git fsck`) before anything changes, and replaced like it (forced: later wiki branches and tags are removed); the wiki's branch follows the copy's `HEAD`. A repository that is skipped, for example because a purge flagged it, is skipped with its wiki. When the snapshot holds no wiki of a repository, a wiki made since is left as it is.

**Pull request refs:** `refs/pull/<n>/head` of the copy comes back for every pull request `<n>` that still exists, with its `refs/pull-requests/<n>/from` link; no pull request rows are created. In place these are the repository's own pull requests; into a new project, only those of the live repository it was copied from whose head branch is in that repository itself (the copy then holds their head commits but has no pull requests); the refs of pull requests from forks are left out and listed in the report (`fork_pull_refs`), since the new repository has no forks. A repository deleted since has none. The refs of pull requests opened after the snapshot, or whose ref the snapshot doesn't hold, are left as they are. In place, the pull requests are then updated as after a push of every branch the restore moved, once the restore released the write locks: a pull request from a branch of the repository follows its restored head (head commit, merge base, divergence, a push entry in its timeline), and approvals of a head that is gone become stale as after a force push: a merge needs a new approval when the branch rule dismisses stale approvals or doesn't count them, while under a plain required-approvals rule a stale approval still counts, as after a push. An open pull request from or into a branch the restore removed is closed, as after a push that deletes the branch (its pull request ref keeps the snapshot's value). A pull request from a fork gets the snapshot's ref back while its row stays as it was until the fork's next push: a merge is refused while the pull request ref and its head branch differ, so it can't merge the restored commit by surprise. A merged or closed pull request just gets its old head back.

If a repository fails, the error lists every repository with its result: `partly restored` when an in-place restore stopped after it started to replace the refs (run it again), `not restored` for a new repository that was deleted again, and the ID of one whose deletion failed too. A copy in a snapshot whose objects lie outside it (a symlink) or that borrows objects (`objects/info/alternates`) is refused.

Not restored: LFS objects, issues, pull request rows (see [pull request exports](backup-pull-requests-and-purge.md)) and settings.

Not done yet: snapshots of organization-root and personal shares (only project shares are snapshotted), snapshots taken with pushes paused (they stay crash-consistent), and a whole-project restore from bundles where the provider takes no snapshots (see below).

A repository that a [secret purge](backup-pull-requests-and-purge.md#removing-rewritten-objects) cleaned is flagged in every earlier snapshot: a restore skips it there (reason `purged`), so the removed objects never come back. The same holds for a repository a restore created: its purge flags the snapshots that hold the repository it was restored from (`project_snapshot_lineage`). A snapshot is never taken while a purge lists the share's snapshots, and a restore also skips a repository whose purge (or the purge of one restored from it) ended after the snapshot was started (`project_snapshot_purge`), flagged or not. The purge time is recorded before a real purge removes anything, so a purge that fails later still counts. A purge also lists the repositories restored from the one it cleans: purge them too. A chain of restores (or of repositories restored from one) longer than 100 is refused, not cut.

### Azure prerequisites

- **Share snapshots of NFS shares** need premium (`FileStorage`) accounts, which is what gitdepo creates. Azure allows **200 snapshots per share**, Azure Backup's included; at the limit a new snapshot fails until older ones are deleted.
- **Reading a snapshot:** the restore reads it on the share's NFS mount, in `[repository.azure] SNAPSHOT_DIR` (default `.snapshot`), in a directory named `@GMT-YYYY.MM.DD-HH.MM.SS` after the snapshot's time. Check on your share that its snapshots appear there before you rely on a restore (`ls <mount>/.snapshot`), and set `SNAPSHOT_DIR` to where they appear.
- **Role:** taking a snapshot is a write on the share (`Microsoft.Storage/storageAccounts/fileServices/shares/write`, already in the provisioner role) and listing one a read. Deleting snapshots (retention, `project-snapshot delete`) needs `Microsoft.Storage/storageAccounts/fileServices/shares/delete`, which Azure can't limit to snapshots: it also allows deleting shares. gitdepo's client sends a `DELETE` only to a share, with exactly one `x-ms-snapshot` header holding a snapshot time and no query parameter but `api-version`, and refuses every other one before it leaves the process. Without the action, retention fails visibly (logged, the cron task reports the error) and snapshots pile up to the limit. A `CanNotDelete` lock on the resource group may also refuse snapshot deletes: check it with one manual `delete`.
- **Cost:** a share snapshot is billed for the data that changed in the share since the snapshot was taken (the first one costs almost nothing, each later one what changed in between), at the share's storage price; for premium provisioned shares the snapshots' used capacity is billed on top of the provisioned size. A busy project with 14 daily snapshots keeps up to about two weeks of churn: estimate it from the share's daily change before turning the snapshots on.
