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

Every bundle of the chain is downloaded and checked first, its checksum and then `git bundle verify`, and applied to a temporary repository; a corrupt chain changes nothing. The target is created (private) if it doesn't exist; an existing one must have no branches or tags, unless `--force` (`force`), which replaces them. The restore is recorded in the audit log as `repo.repository.restored_from_bundle`.

## Open question

An off-cluster recovery copy for critical repositories (a bundle to Blob or S3 after each push, a push mirror, or documentation only) is not decided yet.
