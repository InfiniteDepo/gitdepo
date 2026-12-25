# Disaster recovery: a warm standby in a second region

This page describes how to run a second region that can take over when the first one is lost, and the failover and failback steps (#41). gitdepo has no cross-region replication of its own. The standby is built from the database's replication, the storage's replication or copies, and a second install of the chart that runs no instance until failover. Failover is a manual runbook. Each step below is something an operator does, and what gitdepo does not do is listed at the end.

`tests/dr/kind-failover.sh` runs the whole procedure on a local kind cluster with fakes (see [Testing it](#testing-it)).

## What is where, and how it gets to region B

| Data | Where it lives | How it reaches region B | RPO (what can be lost) |
| --- | --- | --- | --- |
| Everything that isn't git data or a file: users, organizations, permissions, issues, pull requests, reviews, settings, branch and tag rows, Actions runs, package metadata, undelivered webhooks, the audit log | PostgreSQL | A streaming replica (`pg_basebackup -R`, a replication slot), or a cross-region read replica of Azure Database for PostgreSQL flexible server. Both are asynchronous. | The replication lag at the moment of the loss: normally seconds. Watch `pg_stat_replication.replay_lag` on the primary, or the replica lag metric in Azure. |
| Git data: repositories, wikis, pull request refs | The persistence volume, or Azure Files shares with the `by-id` layout ([storage layout](storage-layout.md)) | One of: a geo-redundant storage account (check what your share type offers; premium NFS shares had no geo-redundant option at the time of writing); a scheduled copy of the shares to region B (for example azcopy); bundles with the [off-cluster copy](backups.md#off-cluster-copy) in a container in region B. [Project snapshots](backups.md#project-snapshots) stay in the share's own storage account, so they protect against mistakes, not against losing the region. | Everything pushed since the last copy. Geo-redundant storage: Azure's asynchronous lag. A scheduled copy: its interval. Bundles: `INCREMENTAL_INTERVAL` (default a day) plus up to an hour. |
| LFS objects, attachments, avatars, packages, Actions artifacts and logs, archives | The shared volume (`ha.storage.type: shared`), copied with it, or Azure Blob Storage (`azureblob`) | A geo-redundant account (RA-GRS, GZRS), or object replication to an account in region B. Both are asynchronous. | Files uploaded since the last replication. Their database rows can be newer than the file, and such a download answers 404. |
| Sessions, cache, locks, cron claims, rate limits, queue items | Redis (with `ha.enabled`) or the instance's volume | Not replicated. Region B starts its own Redis, empty. | All of it (see [Redis](#redis-starts-empty)) |
| Code search and issue indexes | The search pods' volumes, Elasticsearch, or the volume (bleve) | Rebuilt in region B | Rebuild after failover |
| `SECRET_KEY`, `JWT_SECRET`, `LFS_JWT_SECRET`, the SSH host keys | Secrets (`ha.existingSecret`, `extraEnvFrom`) or `app.ini` on the volume | The same values in region B, for example a Key Vault both clusters read | Nothing, if they are the same. A different `SECRET_KEY` makes every stored secret unreadable (two-factor secrets, Actions secrets, mirror credentials). A different SSH host key makes clients refuse to connect. |

The database and the git data are replicated separately and at different times. So after a failover the database usually knows about pushes that the copied git data doesn't have: branch rows, tag rows and pull request heads that point at commits region B never received. The reverse can happen too, with git data newer than the database (pushed objects without their rows), and the next "Sync branches" fixes that. [Step 5](#failover) finds the first kind.

### The audit log

The audit log, including its hash chain, is in the database. The replica holds a consistent prefix of it: sealed rows and the chain head are written in the same transactions, so `gitea admin audit verify` passes on the promoted database. The test checks this. What is lost is the rows after the replica's last point, as for any other table.

With [audit shipping](audit-log.md#shipping-to-a-log-service) on, the external log may already hold rows the replica never got. Region B then seals its new rows with the same sequence numbers and different hashes, so the shipped stream shows the chain forking at the failover point. Record the head the promoted database has (`gitea admin audit verify` prints `latest: <seq>:<hash>`) and the time of the failover in the incident record. That record is what explains the fork to an auditor.

### Redis starts empty

Region B's Redis is new, so after failover:

- everyone signs in again (sessions), and caches are rebuilt;
- global locks and cron claims are gone, and scheduled tasks run on their next tick;
- queue items that were waiting or in flight in region A are lost. Some work is queued again from the database at start: undelivered webhooks (`hook_task` rows not yet delivered), pull requests still being checked for conflicts, and mirror updates (their cron task). The rest is lost, notably:
  - mails and UI notifications not yet sent;
  - the effects of pushes still in the `push_update` queue: branch rows, feed entries, webhooks, pull request updates;
  - repository statistics updates.

  The other queues were not checked one by one. Look at Site administration → Monitor → Queues after the start.

Redis persistence (AOF) helps when Redis restarts inside region A. It doesn't help across regions unless Redis itself is replicated there, and nothing in gitdepo depends on that.

## The standby install

Install the chart in region B with the primary's values plus:

```yaml
standby:
  enabled: true
database:
  host: <region B replica, or a DNS name you move to it at failover>
```

The storage values point at region B's copy of the shares or the replicated account, and `ha.redis` at region B's own Redis. The chart then renders everything (Services, Ingress, PVCs, the PodDisruptionBudget, Secrets references) but runs 0 instances and 0 search pods, so nothing writes to the replicated database or storage. The Deployment's strategy stays as it is, so failover changes only the replica count.

The standby can't serve reads before promotion. gitdepo writes to the database at start, so it refuses to start against a hot-standby replica, even in read-only maintenance mode ("cannot execute UPDATE in a read-only transaction"). A read-only region B therefore needs the promotion first.

Keep region B on the same chart version and image as region A. An instance that starts against an older schema runs its migrations, and one that starts against a newer schema refuses to start.

## Failover

1. **Declare the disaster** and note the time.
2. **Fence region A.** Make sure no instance of region A can write again: scale its Deployment to 0 if the cluster still answers, otherwise cut it off from the database and storage (for example remove its private endpoints, stop the cluster, block its ingress). If the old primary comes back after the replica was promoted, two databases accept writes. gitdepo can't detect this.
3. **Promote the database.** For PostgreSQL run `SELECT pg_promote();` on the replica. In Azure, promote the read replica to a standalone server (forced when the primary's region is down). Then make `database.host` (or the DNS name it uses) point at it.
4. **Make region B's storage writable**: fail over the storage account, or mount the latest copy of the shares. If git data comes from bundles, restore them now (`gitdepo admin repo-bundle restore`, [backups](backups.md#restore)).
5. **Start region B read-only** and find what the git data lacks:

   ```sh
   helm upgrade gitdepo ./helm/gitdepo -n gitdepo -f values-region-b.yaml \
     --set standby.enabled=false --set config.maintenance.MODE=read-only
   psql "$DSN" -AtF "$(printf '\t')" -c "$(sh contrib/dr/missing-refs.sh --query)" |
     kubectl -n gitdepo exec -i deploy/gitdepo -- sh -c "$(cat contrib/dr/missing-refs.sh)" missing-refs /var/lib/gitea/git/repositories
   ```

   `contrib/dr/missing-refs.sh` lists every branch and tag the database knows whose commit is not in the repository on disk (`<repo id> <owner/name> <ref> <commit> missing`, or `no-repository` when the whole repository is missing), and exits 1 when it finds any. Pass the shares root as a second argument if it isn't `<root>/.shares`. Writes are refused (503) in this mode, while sign-in, browsing and clones work. Check a few repositories and the audit log (`gitea admin audit verify`), and save the report.
6. **Open writes** (`helm upgrade` without `config.maintenance.MODE`, `replicaCount` as in region A), then **recover the missing refs**: push them again from clones that still have them (developers, CI caches, mirrors) or from bundles, or accept that they are lost and tell their owners. Only then run "Sync branches" and "Sync tags" on the Site administration dashboard. They update the rows from git, so a branch that is still missing is marked deleted. Run `missing-refs.sh` again until it finds nothing that you still expect to recover.
7. **Rebuild the indexes**: reindex code search (Site administration), and the issue index unless it is the database indexer (`ha.enabled` uses that).
8. **Move traffic**: switch the public DNS name, and the SSH name if it is separate, to region B. The record's TTL decides how long clients keep going to region A.
9. **Record the evidence**: the times of steps 1, 3 and 8, the audit head after promotion, the `missing-refs.sh` report and what was recovered. This record supports ISO 27001 A.5.30 and SOC 2 A1.3; so do the test runs below.

Don't run the doctor's `storage-*` checks with `--fix` right after a failover. They delete files that have no database row, and after a failover those are the uploads that arrived after the replica's last point.

## Failback

Never start the old region A as it was. Its database may hold writes that region B never received, so it has diverged; reconcile those rows by hand, or drop them. Instead, rebuild region A as the new standby and switch over as a planned move:

1. Create a new replica of region B's database in region A, copy the shares to region A, and install the chart there with `standby.enabled: true`.
2. Set region B to read-only (`config.maintenance.MODE=read-only`). Wait until the replica's lag is 0, then make a last copy of the shares. Nothing is written meanwhile, so no data is lost.
3. Set region B to standby (`standby.enabled: true`), promote region A's database, upgrade region A with `standby.enabled: false`, and move DNS back.
4. Make region B a standby again, with a new replica of region A.

The same steps, with region A still healthy, are the failover drill: a planned switchover that loses nothing.

## RTO and RPO

What decides them, with targets an installation could start from:

| | Decided by | A starting target |
| --- | --- | --- |
| RPO, database | Replication lag | under 1 minute |
| RPO, git data | The copy interval (or geo-redundant storage's lag) | the copy interval, for example 1 hour. With bundles alone: a day. |
| RPO, files | Storage replication lag | under 15 minutes (geo-redundant storage; Azure gives no SLA for it) |
| RPO, Redis | Not replicated | everything (sessions, queue items in flight) |
| RTO | Time to decide, fencing, database promotion (minutes), storage failover (an account failover can take an hour or more), the read-only checks and recovering missing refs, the DNS TTL | 1 to 4 hours |

Make the git data copy more frequent to bring the git RPO closer to the database's. Practise the runbook to shorten the RTO: most of it is people's time.

## What gitdepo does not do

- It doesn't replicate git data, LFS objects or files to another region, and it doesn't measure how far a copy lags.
- It has no failover command: promotion, fencing, storage failover and DNS are the operator's, and nothing detects two regions writing at once.
- The standby serves nothing until its database is promoted.
- `missing-refs.sh` checks branches and tags only. Pull request refs, wikis, LFS objects and attachments whose data didn't arrive are not found by any check, and their pages or downloads fail.
- Redis contents, and the queue items in it, are lost.

## Testing it

`tests/dr/kind-failover.sh` (see `tests/dr/README.md`) runs on one local kind cluster with two namespaces as the two regions and fakes only: a PostgreSQL primary and streaming replica, and host directories for the volumes, where one copy stands in for share replication. It installs the chart in region A and the standby in region B, creates data, writes more after the copy, deletes region A, promotes the replica and runs the failover steps above. It then checks the data, the read-only refusal, the `missing-refs.sh` report, the recovery push and the audit chain. It needs docker, kind, kubectl and helm, and exits 2 ("skipped") without them. It isn't run in CI.
