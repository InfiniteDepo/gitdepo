# Repository backups (bundles)

gitdepo can keep a per-repository backup as git bundles, restorable for one repository without restoring the volume or the database (#652).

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
