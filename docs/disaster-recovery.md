# Disaster recovery: a warm standby in a second region

This page describes how to run a second region that can take over when the first one is lost, and the failover and failback steps (#41). gitdepo has no cross-region replication of its own. The standby is built from the database's replication, the storage's replication or copies, and a second install of the chart that runs no instance until failover. Failover is a manual runbook. Each step below is something an operator does, and what gitdepo does not do is listed at the end.

`tests/dr/kind-failover.sh` runs the whole procedure on a local kind cluster with fakes (see [Testing it](#testing-it)).

## What is where, and how it gets to region B

| Data | Where it lives | How it reaches region B | RPO (what can be lost) |
| --- | --- | --- | --- |
| Everything that isn't git data or a file: users, organizations, permissions, issues, pull requests, reviews, settings, branch and tag rows, Actions runs, package metadata, undelivered webhooks, the audit log | PostgreSQL | A streaming replica (`pg_basebackup -R`, a replication slot), or a cross-region read replica of Azure Database for PostgreSQL flexible server. Both are asynchronous. | The replication lag at the moment of the loss: normally seconds. Watch `pg_stat_replication.replay_lag` on the primary, or the replica lag metric in Azure. |
| Git data: repositories, wikis, pull request refs | The persistence volume, or Azure Files shares with the `by-id` layout ([storage layout](storage-layout.md)) | One of: a geo-redundant storage account (check what your share type offers; premium NFS shares had no geo-redundant option at the time of writing); a scheduled copy of the shares to region B (for example azcopy); bundles with the [off-cluster copy](backups.md#off-cluster-copy) in a container in region B. [Project snapshots](backups.md#project-snapshots) stay in the share's own storage account, so they protect against mistakes, not against losing the region. | Everything pushed since the last copy. Geo-redundant storage: Azure's asynchronous lag. A scheduled copy: its interval. Bundles: `INCREMENTAL_INTERVAL` (default a day), plus up to an hour until the hourly `repo_bundles` run writes it, plus the off-cluster copy (queued at once; a failed one waits for the next hourly run). Bundles hold branches and tags only: wikis, pull request refs and LFS objects are not in them. |
| LFS objects, attachments, avatars, packages, Actions artifacts and logs, archives | The shared volume (`ha.storage.type: shared`), copied with it, or Azure Blob Storage (`azureblob`) | A geo-redundant account (RA-GRS, GZRS), or object replication to an account in region B. Both are asynchronous. | Files uploaded since the last replication. Their database rows can be newer than the file, and such a download answers 404. |
| Sessions, cache, locks, cron claims, rate limits, queue items | Redis (with `ha.enabled`) or the instance's volume | Not replicated. Region B starts its own Redis, empty. | All of it (see [Redis](#redis-starts-empty)) |
| Code search and issue indexes | The search pods' volumes, Elasticsearch, or the volume (bleve) | Rebuilt in region B | Rebuild after failover |
| `SECRET_KEY`, `JWT_SECRET`, `LFS_JWT_SECRET`, the SSH host keys, the Git pods' `TOKEN_KEY` (`gitPods.existingSecret`) | Secrets (`ha.existingSecret`, `extraEnvFrom`) or `app.ini` on the volume | The same values in region B, for example a Key Vault both clusters read | Nothing, if they are the same. A different `SECRET_KEY` makes every stored secret unreadable (two-factor secrets, Actions secrets, mirror credentials). A different SSH host key makes clients refuse to connect. |

The database and the git data are replicated separately and at different times. So after a failover the database usually knows about pushes that the copied git data doesn't have: branch rows, tag rows and pull request heads that point at commits region B never received. The reverse can happen too, with git data newer than the database (pushed objects without their rows), and the next "Sync branches" fixes that. [Step 5](#failover) finds the first kind.

### The audit log

The audit log, including its hash chain, is in the database. The replica holds a consistent prefix of it: sealed rows and the chain head are written in the same transactions, so `gitea admin audit verify` passes on the promoted database. The test checks this. What is lost is the rows after the replica's last point, as for any other table.

With [audit shipping](audit-log.md#shipping-to-a-log-service) on, the external log may already hold rows the replica never got. Region B then seals its new rows with the same sequence numbers and different hashes, so the shipped stream shows the chain forking at the failover point. Record the head the promoted database has (`gitea admin audit verify` prints `latest: <seq>:<hash>`, or read `SELECT seq, hash FROM audit_chain_head` on the promoted database) and the time of the failover in the incident record. That record is what explains the fork to an auditor.

To show where the fork is, take the last shipped event before the loss (or a head recorded earlier, for example in the last drill) as an anchor: `gitea admin audit verify --anchor <seq>:<hash>` passes when region B's chain holds that exact row, and fails with reason `anchor` when the row is past what the replica received or differs. Try older shipped events until one passes: the fork is between the last one that passes and the first one that fails.

Retention keeps working across the failover: the anchor of the last [purge](audit-log.md#retention-and-volume) (`anchor_seq` in `audit_chain_head`, and its `audit.purge` entry) is replicated with the rows, and `verify` starts there. A purge that region A ran after the replica's last point is not in region B, so region B still holds those rows and purges them on its own next run, with a different `audit.purge` entry than the shipped stream shows.

### Redis starts empty

Region B's Redis is new, so after failover:

- everyone signs in again (sessions), and caches are rebuilt;
- global locks and cron claims are gone, and scheduled tasks run on their next tick;
- queue items that were waiting or in flight in region A are lost. Some work is queued again from the database, at start or by a scheduled task:
  - `webhook_sender`: undelivered webhooks (`hook_task` rows not yet delivered), at start (see [webhooks](#webhooks-after-a-failover));
  - `pr_patch_checker`: pull requests still being checked for conflicts, at start;
  - `repo_move`: storage moves that were running, at start;
  - `mirror`: mirror updates, by `update_mirrors`;
  - `pr_auto_merge`: scheduled auto merges by `start_scheduled_auto_merges`, the others on the pull request's next commit status;
  - `merge_queue`: by `process_merge_queues`;
  - `repo_bundle_offcluster`: bundles not copied yet, by the hourly `repo_bundles` run;
  - `secret_scanning`, `dependency_graph`, `vulnerability_rematch`: by their scans (`secret_scanning_scan`, `dependency_graph_scan`, `vulnerability_mirror_update`);
  - `code_indexer`, `issue_indexer`: rebuilt anyway ([step 7](#failover)).

  The rest is lost:
  - `mail` and `notification-service`: mails and UI notifications not yet sent;
  - `push_update`: the effects of pushes still in the queue (branch rows, feed entries, webhooks, pull request updates), which `missing-refs.sh` and "Sync branches" partly repair;
  - `notification_queue` (feed entries), `repo_stats_update` and `stats_recalc` (statistics, recomputed on the next push or by `check_repo_stats`), `branch_sync` and `tag_sync` (run "Sync branches"/"Sync tags" again);
  - `repo-archive`: archives being generated (the next download asks again);
  - `task`: migrations not started yet (retry them from the repository page);
  - `actions_ready_job`: jobs waiting for a finished job's result to be emitted (a run that stays blocked needs a rerun);
  - `merge_forward`, `secret_scanning_text` and `activitypub_inbox_delivery`.

  Look at Site administration → Monitor → Queues after the start.

Redis persistence (AOF) helps when Redis restarts inside region A. It doesn't help across regions unless Redis itself is replicated there, and nothing in gitdepo depends on that.

### Webhooks after a failover

Region B delivers every `hook_task` row the replica has as undelivered, at its first start, also in read-only mode. That includes deliveries region A made after the replica's last point (their "delivered" update didn't arrive), so receivers can get them twice: they should drop a delivery whose `X-Gitea-Delivery` UUID they already handled. Deliveries whose row was created after that point are lost with it; their events (a push, a comment) may be in the database or not, as for any other table. A receiver can also get a push event for a branch the git data lacks ([step 5](#failover)), and a CI job it starts then fails to fetch it. After the failover, check the "Recent deliveries" of the important webhooks (repository, organization and system webhooks) and use "Replay" for a delivery a receiver missed.

### Actions runners and DNS

Runners keep their registration: runner rows and tokens are in the database. A runner reaches whatever the instance URL it was registered with resolves to, so it follows the DNS switch ([step 8](#failover)), and until its resolver's TTL runs out it keeps trying region A. Runners that ran in region A are gone with it; region B needs its own. Jobs that were running at the loss stay "running" in the database until the zombie task check marks them failed (`[actions] ZOMBIE_TASK_TIMEOUT`, default 10 minutes, without a runner update), then rerun them. Lower the DNS TTL of the public name (and of the SSH name) well before a planned switchover, for example to 60 seconds, since clients keep the old TTL until it expires.

### Git pods and Azure Files

With [project Git pods](git-pods.md), the Deployments, Services, Secrets and PVCs `<release>-git-<share>` are not part of the chart: the controller in the main instances creates them in its own cluster. So:

- **On the standby** there are no instances, so no controller and no Git pods, as it should be: a Git pod in region B would mount a share and write to it. Don't restore region A's Git pod objects into region B's namespace (a cluster backup tool would), and check that none runs (`kubectl -n gitdepo get deploy`: every `<release>-git-*` at 0).
- **After the failover** the replicated `git_pod_share` rows still say which shares had running pods. Until region B's controller has run its first reconcile (`RECONCILE_INTERVAL`, default 30 seconds) and the pods are ready, git over HTTP to those shares fails. Check in the read-only phase that *Site administration → Storage* lists every share as running (or scaled to zero) before you open writes.
- **Share volumes** (`PERSISTENT_VOLUMES`, which Azure Files needs): region B needs a PersistentVolume for each share's PVC before its pods can start; without one, the share's git runs on the main instances, which must then mount it. `gitea admin git-pods pv-manifests` prints them from the database, so it names the storage accounts in `azure_storage_share`: after a failover of those accounts (geo-redundant storage keeps their names) the printed PVs fit, after a copy to other accounts they don't, and you edit the account in each PV yourself. gitdepo doesn't rewrite `azure_storage_share`, so with copies in other accounts the Azure provisioner in region B still addresses region A's accounts for new shares of those organizations: that case isn't supported.
- **Network**: the private endpoints the provisioner made are in region A's network. Region B's cluster needs its own route to every account (a private endpoint in its network and the DNS record) before it mounts a share.
- **Main instances** mount the shares too (`STORAGE_SHARES_ROOT`), with the same rule: region B's copy or the failed-over account, never region A's.

### One instance without `ha.enabled`

Without `ha.enabled`, queues are LevelDB files on the volume (`<APP_DATA_PATH>/queues`), sessions are files, and the issue and code indexes are bleve directories (`<APP_DATA_PATH>/indexers`). A copy of the volume taken while the instance runs copies them in the middle of writes, so they can be inconsistent: a queue can hand out items region A had already handled (duplicate mails), or not open. Before region B's first start, delete `queues` and `indexers` in region B's copy (with the chart's image: `/var/lib/gitea/queues` and `/var/lib/gitea/indexers`). Their contents are then lost as with [Redis](#redis-starts-empty), and step 7 rebuilds the indexes. Everything else in this page applies unchanged. `tests/dr/kind-failover.sh` runs this case: one instance, no Redis, the volume copied once.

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
4. **Make region B's storage writable**: fail over the storage account, or mount the latest copy of the shares. If git data comes from bundles, restore them with `kubectl -n gitdepo exec deploy/gitdepo -- gitea admin repo-bundle restore …` ([backups](backups.md#restore), which writes the command as `gitdepo`; the chart's image has the binary as `gitea`). Read-only mode refuses a restore, so restore right after step 6 opens writes, before you push missing refs by hand; until then step 5 reports those refs as missing.
5. **Start region B read-only** and find what the git data lacks:

   ```sh
   helm upgrade gitdepo ./helm/gitdepo -n gitdepo -f values-region-b.yaml --wait \
     --set standby.enabled=false --set config.maintenance.MODE=read-only
   psql service=gitdepo -v ON_ERROR_STOP=1 -AtF "$(printf '\t')" -c "$(sh contrib/dr/missing-refs.sh --query)" >refs.tsv
   kubectl -n gitdepo exec -i deploy/gitdepo -- sh -c "$(cat contrib/dr/missing-refs.sh)" missing-refs \
     /var/lib/gitea/git/repositories <refs.tsv >missing-refs.txt; echo "exit $?"
   ```

   `service=gitdepo` names an entry of a [connection service file](https://www.postgresql.org/docs/current/libpq-pgservice.html) (`~/.pg_service.conf`, or the file `PGSERVICEFILE` names) with the promoted database's host, port, database name, user and `sslmode`. Keep the password out of it and out of the command: put it in a [password file](https://www.postgresql.org/docs/current/libpq-pgpass.html) (`~/.pgpass`, or the file `PGPASSFILE` names, mode 0600), which psql reads by itself. A password in a connection string or URL ends up in the shell history and the process list.

   `contrib/dr/missing-refs.sh` lists every branch and tag the database knows whose commit is not in the repository on disk (`<repo id> <owner/[project/]name> <ref> <commit> missing`, or `no-repository` when the whole repository is missing). It exits 0 when it found nothing, 1 when it found something, and 2 when its input is incomplete: the query ends with a trailer row that counts the rows, so a failed or cut-off psql never reads as "nothing missing". Only exit 0 or 1 is an answer. Pass the shares root as a second argument if it isn't `<root>/.shares`. Writes are refused (503) in this mode, while sign-in, browsing and clones work. Check a few repositories and the audit log (`gitea admin audit verify`), and save `refs.tsv` and the report.

   **Don't delete or reinitialize missing repositories now.** The cron task `delete_missing_repos` and the dashboard's "Delete all repositories missing their Git files" delete the rows of every repository whose directory isn't there, with its issues, pull requests and settings; "Reinitialize all missing Git repositories" puts empty repositories in their place, which hides them from `missing-refs.sh`. After a failover, such a repository is usually one the copy hasn't brought yet. Keep `delete_missing_repos` off in region B's config (it is off by default) until the git data is complete.
6. **Open writes** (`helm upgrade --wait` without `config.maintenance.MODE`, `replicaCount` as in region A), then **recover the missing refs**: push them again from clones that still have them (developers, CI caches, mirrors) or from bundles, or accept that they are lost and tell their owners. Only then run "Sync branches" and "Sync tags" on the Site administration dashboard. They update the rows from git, so a branch that is still missing is marked deleted. Run `missing-refs.sh` again until it exits 0, or exits 1 naming only refs you accepted as lost.
7. **Rebuild the indexes**: reindex code search (Site administration), and the issue index unless it is the database indexer (`ha.enabled` uses that).
8. **Move traffic**: switch the public DNS name, and the SSH name if it is separate, to region B. The record's TTL decides how long clients keep going to region A.
9. **Record the evidence**: the times of steps 1, 3 and 8, the audit head after promotion (and the anchor check, see [the audit log](#the-audit-log)), the `missing-refs.sh` report and what was recovered. This record supports ISO 27001 A.5.30 and SOC 2 A1.3; so do the test runs below.

Don't run the doctor's `storage-*` checks with `--fix` right after a failover. They delete files that have no database row, and after a failover those are the uploads that arrived after the replica's last point.

## Failback

Never start the old region A as it was. Its database may hold writes that region B never received, so it has diverged; reconcile those rows by hand, or drop them. Instead, rebuild region A as the new standby and switch over as a planned move. Region B stops writing completely before region A is promoted, so nothing is lost:

1. **Make region A a standby.** Create a new replica of region B's database in region A, copy the shares to region A, and install the chart there with `standby.enabled: true`. Check that no instance and no Git pod runs there (`kubectl -n gitdepo get deploy`).
2. **Set region B to read-only** (`helm upgrade --wait … --set config.maintenance.MODE=read-only`) and wait until Site administration → Monitor → Queues shows no waiting items: read-only mode refuses users' writes, but queued work and the audit sealer still write.
3. **Stop every writer in region B**, its Git pods included. Scale the instances to 0 first (`helm upgrade --wait … --set standby.enabled=true`), so no controller is left to start a Git pod, then every Deployment of the release, by its label (the chart's and the Git pods' Deployments carry `app.kubernetes.io/instance=<release>`, see [Git pods](git-pods.md#helm)), so another workload in the namespace is left alone:

   ```sh
   kubectl -n gitdepo scale deployment -l app.kubernetes.io/instance=gitdepo --replicas=0
   kubectl -n gitdepo wait pod -l app.kubernetes.io/instance=gitdepo --for=delete --timeout=10m
   kubectl -n gitdepo get deploy -l app.kubernetes.io/instance=gitdepo    # every one at 0, the <release>-git-* ones included
   ```

4. **Wait until region A's replica has everything.** Nothing writes now, so region B's WAL position stays put: `SELECT pg_current_wal_lsn();` on region B, and `SELECT pg_last_wal_replay_lsn();` on region A's replica, repeated until both are the same. With Azure Database for PostgreSQL, wait until the replica lag metric is 0 and use the planned promotion, which waits for the replica too. Then make the last copy of the shares to region A.
5. **Record the audit chain head on both sides** and compare: `SELECT seq, hash, anchor_seq FROM audit_chain_head;` on region B and on region A's replica must return the same row. Keep both in the record; if they differ, the replica isn't caught up: go back to step 4.
6. **Promote region A's database**, upgrade region A with `standby.enabled: false --wait` (read-only first if you want to check it), and run `gitea admin audit verify --anchor <seq>:<hash>` there with the head of step 5: it must pass. Then move DNS back.
7. **Make region B a standby again**, with a new replica of region A's database. Its old database must not be started as a primary again.

The same steps, with region A still healthy, are the failover drill: a planned switchover that loses nothing.

## RTO and RPO

What decides them, with targets an installation could start from:

| | Decided by | A starting target |
| --- | --- | --- |
| RPO, database | Replication lag | under 1 minute |
| RPO, git data | The copy interval (or geo-redundant storage's lag) | the copy interval, for example 1 hour. With bundles alone: `INCREMENTAL_INTERVAL` plus up to an hour and the copy time, a day and more by default, and only branches and tags. |
| RPO, files | Storage replication lag | under 15 minutes (geo-redundant storage; Azure gives no SLA for it) |
| RPO, Redis | Not replicated | everything (sessions, queue items in flight) |
| RTO | Time to decide, fencing, database promotion (minutes), storage failover (an account failover can take an hour or more), the read-only checks and recovering missing refs, the first Git pods reconcile, the DNS TTL | 1 to 4 hours |

Make the git data copy more frequent to bring the git RPO closer to the database's. Practise the runbook to shorten the RTO: most of it is people's time.

## What gitdepo does not do

- It doesn't replicate git data, LFS objects or files to another region, and it doesn't measure how far a copy lags.
- It has no failover command: promotion, fencing, storage failover and DNS are the operator's, and nothing detects two regions writing at once.
- The standby serves nothing until its database is promoted.
- `missing-refs.sh` checks branches and tags only. Pull request refs, wikis, LFS objects and attachments whose data didn't arrive are not found by any check, and their pages or downloads fail.
- Redis contents, and the queue items in it, are lost.
- It doesn't move Git pods, PersistentVolumes or private endpoints to region B, and doesn't rewrite the storage accounts it recorded.

## Testing it

`tests/dr/kind-failover.sh` (see `tests/dr/README.md`) runs on one local kind cluster with two namespaces as the two regions and fakes only: a PostgreSQL primary and streaming replica, and host directories for the volumes, where one copy stands in for share replication. It installs the chart in region A and the standby in region B, creates data, writes more after the copy, deletes region A, promotes the replica and runs the failover steps above. It then checks the data, the read-only refusal, the `missing-refs.sh` report, the recovery push and the audit chain against the head the replica had. It runs the case of [one instance without `ha.enabled`](#one-instance-without-haenabled). It needs docker, kind, kubectl and helm, and exits 2 ("skipped") only without them; any failure exits 1. It isn't run in CI. `contrib/dr/missing-refs_test.sh` checks the script's answers, including a failed psql and a missing trailer, without a database.

Not covered by the test: Redis (`ha.enabled`), Git pods, Azure Files, object storage outside the volume, search pods and the failback. Practise those in a drill on a staging installation.
