# High availability: several active instances

gitdepo is being made to run as several active, interchangeable instances (pods) behind one load balancer, sharing one database, one Redis and one repository volume ([#23](https://github.com/InfiniteDepo/gitdepo/issues/23)). This page lists what is in place so far.

## Required settings

`[global_lock] SERVICE_TYPE = redis` marks an installation with several instances. An instance of such an installation refuses to start while a setting below keeps state to itself, and its log lists each one with what to set instead. With the default `memory`, nothing is checked.

| Setting | Refused | Set instead |
|---|---|---|
| `[queue] TYPE`, and `TYPE` in each `[queue.<name>]` that sets one (also `[queue.task]` when the old `[task] QUEUE_TYPE` sets it) | `level`, `channel`, `persistable-channel`; `immediate` and `dummy` (not for production) | `TYPE = redis` |
| `CONN_STR` of each redis queue | none (it defaults to `127.0.0.1`), a loopback address, a socket (`redis+socket://`, `network=unix`) | a Redis every instance reaches |
| `[session] PROVIDER` | `memory`, `file` | `db` (or `redis`; `mysql`, `postgres`, `couchbase` and `memcache` are accepted too) |
| `[session] PROVIDER_CONFIG` (redis, memcache) | none, a loopback address, a socket | a server every instance reaches |
| `[cache] ADAPTER` | `memory`, `twoqueue` | `redis` or `memcache` |
| `[cache] HOST` (redis, memcache) | none (redis defaults to `127.0.0.1`), a loopback address (`localhost`, `127.0.0.1`, `::1`, also one node of a `redis+cluster://` list or one server of a memcache `;` list), a socket | a host every instance reaches |
| `STORAGE_TYPE` of `[lfs]` (when `[server] LFS_START_SERVER = true`), `[attachment]` (when `ENABLED`), `[avatar]`, `[repo-avatar]`, `[packages]` (when `ENABLED`), `[repo-archive]`, `[storage.actions_log]` and `[actions.artifacts]` (when `[actions] ENABLED`) | `local` (the default), unless `SHARED = true` | `azureblob` (or `minio`), set once in `[storage]` or per section; or keep `local` with `SHARED = true` (see below) |
| `[indexer] ISSUE_INDEXER_TYPE` | `bleve` (the default) | `db`, `elasticsearch` or `meilisearch` |
| `[indexer] REPO_INDEXER_TYPE`, when `REPO_INDEXER_ENABLED = true` | `bleve`, `zoekt` | `elasticsearch`, or `REPO_INDEXER_ENABLED = false` |

```ini
[global_lock]
SERVICE_TYPE = redis
SERVICE_CONN_STR = redis://redis.example.internal:6379/0

[queue]
TYPE = redis
CONN_STR = redis://redis.example.internal:6379/1

[session]
PROVIDER = db

[cache]
ADAPTER = redis
HOST = redis://redis.example.internal:6379/2

[storage]
STORAGE_TYPE = azureblob
; AZURE_BLOB_ENDPOINT, AZURE_BLOB_ACCOUNT_NAME, AZURE_BLOB_ACCOUNT_KEY, AZURE_BLOB_CONTAINER
```

The repositories (`[repository] ROOT`, and `STORAGE_SHARES_ROOT` with the by-id layout, see [storage-layout.md](storage-layout.md)) are not checked: every instance must mount the same volume there, as the check can't tell a shared file system from a local disk.

`SHARED = true` tells the check that a `local` storage's `PATH` is on a volume every instance mounts (Azure Files, NFS), like the repositories. Set it in `[storage]` for every storage (`[storage.<name>]` and sections such as `[lfs]` that set their own `STORAGE_TYPE = local` use it), or in one section (`[lfs]`, `[storage.packages]`, …), which wins. It changes nothing else: if the path is really on each instance's own disk, every instance sees only the files it wrote itself, and nothing warns you.

```ini
[storage]
STORAGE_TYPE = local
PATH = /mnt/shared/data
SHARED = true
```

The search indexes are not files you can share this way: bleve and zoekt keep their index on the instance that built it and lock it, so the other instances would search an index they never update.

To run several instances on one host for tests, set `[global_lock] ALLOW_LOCAL_BACKENDS = true`: the instance then starts and logs the same list as a warning. Don't set it in production.

## Kubernetes

The Helm chart (`helm/gitdepo`) sets all of the above with `ha.enabled: true` and `replicaCount` of 2 or more; see [its README](../helm/gitdepo/README.md#high-availability). Besides the settings, every instance needs:

- the same `SECRET_KEY`, `[oauth2] JWT_SECRET` and `[server] LFS_JWT_SECRET`. A single instance generates them and saves them in its `app.ini`; several instances must get them from configuration (the chart reads them from a Secret and gives each instance its own `app.ini`, so no two instances write one file). `JWT_SECRET` signs package registry tokens (`docker login`), Actions runtime tokens and artifact links whatever `JWT_SIGNING_ALGORITHM` is, so with a different one per instance these fail on every instance but the one that issued them. When an existing installation becomes HA, copy all three from its `app.ini`: a new `SECRET_KEY` makes stored secrets (two-factor, Actions secrets, mirror credentials) unreadable;
- one data directory (`APP_DATA_PATH`) on the shared volume, for the key files an instance creates at its first start: the OAuth2 and Actions ID token signing keys and the built-in SSH server's host keys. Each is written to a temporary file, synced, and then hard-linked to its name, so no instance ever reads one half written (not even on NFS, or after a crash while writing) and instances starting at the same time all use the one key the first of them linked. `gitdepo actions rotate-id-token-key` replaces the ID token key in place; every instance reads the key files again within a minute (see [`actions-id-tokens.md`](actions-id-tokens.md));
- the git home (`[git] HOME_PATH`, default `APP_DATA_PATH/home`) on the shared volume or on each instance's disk; every instance rewrites its `.gitconfig` when it starts, and a write waits up to 10 seconds for another instance holding the file's lock. A `.gitconfig.lock` left by an instance killed while writing (SIGKILL, node loss) is never removed by itself, since removing it could break a live instance's write: after waiting for it, an instance starts with the config a previous start completed (without the changes of `[git.config]`, logged as an error) and refuses to start when no start of this version completed it (the last step of a start writes `gitdepo.configversion`, which a version bumps when it needs other keys). Delete the lock by hand when no instance is writing;
- readiness on `/api/healthz`, which checks the database and cache, and liveness on something that doesn't (the chart uses the HTTP port), or an outage of the database or Redis restarts every instance at once.

`contrib/ha/kind-smoke.sh` runs the chart with two instances on a local kind cluster (PostgreSQL, Redis and a shared host directory as the `ReadWriteMany` volume), pushes over HTTP and opens a pull request through the API, then keeps cloning and calling the API through the Service while one pod is deleted and another's node is drained, and fails if a request still fails after two retries. It also checks that a `RUN_AT_START` task ran once across the instances and that a task scheduled every 20 seconds ran at most once per tick.

Git over HTTP of repositories in projects can run in project Git pods instead, kept by a controller in the instances: see [git-pods.md](git-pods.md).

## PgBouncer

Every instance keeps up to `[database] MAX_OPEN_CONNS` (default 30) connections, and the search pods theirs, so a server's `max_connections` limits how many instances you can run. PgBouncer pools them: the instances connect to it, and it shares a fixed number of server connections between them. The chart adds it with `pgbouncer.enabled` ([chart README](../helm/gitdepo/README.md#pgbouncer)); outside Kubernetes, the same settings apply.

**Transaction pooling is safe for gitdepo**, and the chart's default: PgBouncer gives a client a server connection only for one transaction (or one statement outside a transaction). That breaks code that keeps state on a connection between transactions, which gitdepo doesn't:

- **Prepared statements.** gitdepo's PostgreSQL driver is pgx (`jackc/pgx/v5` under xorm), which prepares each statement on the protocol level and caches it per connection. PgBouncer tracks these with `max_prepared_statements` above 0 (1.21 or later; the chart sets 512, pgx's cache size) and prepares them again on whichever server connection runs them; pgx's `DEALLOCATE ALL` is handled from 1.22 (PgBouncer's changelog, 1.22.0). The chart pins 1.26.2. With an older PgBouncer or `max_prepared_statements = 0`, add `default_query_exec_mode=exec` to the connection string (`database.name: gitdepo?default_query_exec_mode=exec`): pgx then sends each statement unnamed, which works in transaction mode at the cost of a parse per query. Session mode works too, but see below.
- **No session state.** gitdepo takes no advisory locks, uses no `LISTEN`/`NOTIFY`, temporary tables, cursors held across transactions or `SET` of session settings: the locks between instances are in Redis (`[global_lock]`), and row locks (`SELECT … FOR UPDATE`, conditional `UPDATE`s) live inside one transaction. The one exception is `[database] SCHEMA`: the driver sets `search_path` once per connection, which transaction pooling would lose. The chart refuses `pgbouncer.poolMode: transaction` with `config.database.SCHEMA`; use `session`, or drop `SCHEMA` and set the search path on the role (`ALTER ROLE gitdepo SET search_path = gitdepo, public`).
- **Long transactions** hold a server connection for their whole length (migrations at start, a large repository deletion, the audit purge). They don't break anything, but the pool must have room for them besides the short requests: `reserve_pool_size` adds connections when clients wait more than 5 seconds. A client waits at most `query_wait_timeout` (120 s) for a connection, then gets an error.
- **Session mode** gives each client connection its own server connection for as long as the client keeps it, and the instances keep theirs: `[database] MAX_IDLE_CONNS` defaults to `MAX_OPEN_CONNS` and `CONN_MAX_IDLETIME` to never. So `poolSize` must be at least the client connections that can land on one pod (instances × `MAX_OPEN_CONNS` plus the search pods'), or lower `MAX_IDLE_CONNS` and set `CONN_MAX_IDLETIME` (for example `1m`); otherwise clients wait for a connection and time out.
- **Connections stay on one PgBouncer pod.** pgx keeps its connections until `[database] CONN_MAX_LIFETIME` (default never on PostgreSQL), so after a PgBouncer pod restarts, the instances' connections stay on the others. Set `CONN_MAX_LIFETIME` (the AKS production example uses `30m`) so they spread again.

Checked with PgBouncer 1.22 in transaction mode (the chart's settings) in front of PostgreSQL 16: about 40 PostgreSQL integration tests (issues in parallel, pull request create, merge and merge queue, reviews, transfers, the audit log) pass through it, starting from an empty database (so the migrations ran through it too). With `max_prepared_statements = 0` the same tests fail with `prepared statement "stmtcache_…" already exists`. The pinned 1.26.2 image (the chart's ini, with and without client TLS and `verify-full`) was checked with the migrations of an empty database and concurrent API writes; with `max_prepared_statements = 0` the instance couldn't serve until `default_query_exec_mode=exec` was added.

When a PgBouncer pod stops (rolling update, drain), the chart sends it `SIGINT` after its endpoint is removed: PgBouncer lets the transactions in flight finish, then closes. The instances' connections to that pod break; pgx opens new ones on the next query (to another pod), so a request in the middle of a transaction on that pod fails, as when a database fails over.

## Locks across instances (`[global_lock]`)

Some changes must never run twice at once for the same object, because they work on one git repository or one set of rows. gitdepo takes a lock for each of them:

| Lock | Held while |
|---|---|
| `pull_working_<pull request ID>` | a pull request is updated, retargeted, merged (also by the merge queue or by hand) or checked for conflicts (creating one takes no lock: its number comes from the database) |
| `repo_working_<repository ID>`, `repo_working_group-<project ID>` | a repository is transferred, moved between projects or restored from the trash, and a project is renamed |
| `wiki_working_<repository ID>` | a wiki page is edited or deleted |
| `pull_merge_<repository ID>_<branch>` | a pull request is merged into that branch (taken after `pull_working_`) |
| `repo_write_<repository ID>` (shared/exclusive) | shared by every change of a repository's git data, exclusive while a [storage move](storage-layout.md#moving-a-repository-to-another-share) switches it |
| `repo_move_<move ID>` | a storage move runs (another instance skips it) |
| `repo_bundle_<repository ID>` | a [bundle](backups.md) of the repository is written (from reading the last bundle to writing its row), and a real [object purge](backup-pull-requests-and-purge.md#removing-rewritten-objects) runs (taken before `repo_write_`) |
| `mirror_pull_sync_<repository ID>` | a pull mirror is synced (its repack and prune must not overlap a fetch) |
| `runner_fetch_<runner ID>_<request key>` | an Actions runner fetches tasks with a request key |
| `maven_upload_<package>`, `pkg_<owner>_arch_pkg_<group>`, `pkg_<owner>_arch_db_<group>` | a Maven file is uploaded, an Arch package is pushed or removed and its database rebuilt (the package writes stop when the lock is lost; the lookups before them don't) |
| `mirror_push_sync_<push mirror ID>` | a push mirror is pushed (a sync request while another runs is not waited for: the queue retries it later, `POST /repos/{owner}/{repo}/push_mirrors-sync` answers `409 Conflict`) |
| `merge_forward_<repository ID>` | a merge forward cascade runs in a repository (a second cascade goes back to the queue and is retried, so two instances never open the same step pull request twice; a cascade whose lock is lost stops and is retried too, skipping the steps done) |
| `secret_scan_<repository ID>` | a repository's code or text (issues, comments) is scanned for secrets |
| `dependency_scan_<repository ID>` | a repository's dependencies are scanned or its vulnerability alerts matched again |
| `code_indexer_<repository ID>`, `repo_stats_<repository ID>` | a repository's code search index or language statistics are updated (two runs could store an older commit after a newer one; a run that finds the repository busy goes back to the queue instead of holding a worker) |
| `contributor_stats_<cache key>` | the contributors graph of a repository is computed (other instances answer "being generated") |
| `container_upload_<owner ID>_<image>` | a container blob upload creates or finds the image's upload version |
| `bitbucket_import_<organization ID>` | a Bitbucket import runs into an organization (a second one is refused) |
| `saml_assertion_<source ID>_<hash>`, `saml_logout_<source ID>_<hash>` | a SAML assertion or logout request ID is checked and marked as used (a concurrent second use is refused as a replay) |
| `secret_poster_notices_<user ID>_<day>` | the daily count of secret alert mails to a poster is read and raised |
| `ai_stream_<user ID>_<n>` | a user's request to an [AI provider](ai.md) is open (`n` is 0 or 1: at most two per user over all instances; a third is refused as busy, and a request whose lock is lost is cancelled) |
| `git_pods_controller` | an instance is the [Git pods](git-pods.md) controller (the others try again every 5 seconds) |
| `git_pod_scale_<share>` | a change of a share's Git pod replicas and state: a wake, the controller's idle scale-down and repairs ([Git pods](git-pods.md#scale-to-zero-and-wake)) |

```ini
[global_lock]
; memory (default): the locks hold within one process, enough for a single instance.
; redis: the locks hold across every instance using the same Redis. Required for several instances.
SERVICE_TYPE = redis
SERVICE_CONN_STR = redis://redis.example.internal:6379/0
```

`SERVICE_CONN_STR` takes the same forms as `[queue] CONN_STR` (`rediss://`, `redis+sentinel://`, `redis+cluster://`). Every lock key starts with `gitdepo:globallock:`, whatever the installation, so give each installation its own Redis database (or its own Redis) for `[global_lock]`: two installations on one database would wait for each other's locks.

Use a single Redis primary without replica failover for `[global_lock]` (for example Azure Cache for Redis Standard, or Premium without geo-replication). Redis replicates asynchronously: when a replica is promoted after the primary fails, a lock written just before may be missing on it, and a second instance can take a lock the first one still holds.

How the Redis locks behave:

- A lock is a Redis key `gitdepo:globallock:<lock>` set with `SET NX PX` to a random token, with a 30 second lease.
- The holder renews the lease every 10 seconds, so a long merge or transfer keeps its lock. If an instance dies, its locks are free again within 30 seconds.
- Renewal and release only touch the key while it still holds the holder's token, so an instance never removes or extends another instance's lock.
- If the lock can't be renewed (Redis unreachable for most of a lease, or the key taken over), the context of the work under it is cancelled about 10 seconds before the lease runs out.
- If an instance can't reach Redis to take a lock, the change fails with an error instead of running unlocked. A conflict check that couldn't take its lock is queued again.
- An instance waiting for a lock asks again every 100 ms until it gets it or its request ends. For a pull request merge, the second request then sees that the pull request is already merged and is refused.

## Scheduled tasks on one instance

Every instance runs the cron scheduler, so with `[global_lock] SERVICE_TYPE = redis` each scheduled task takes two global locks before it runs:

| Lock | Held |
|---|---|
| `cron_tick_<task>` | by a scheduled run, or a run at start (`RUN_AT_START`), from the moment the run starts until shortly before the next scheduled run (a tenth of the interval before it, at most a minute), however long the run takes |
| `cron_<task>` | by every run, scheduled or started by hand, while it runs |

- The instance that gets both runs the task; the others skip that run and write nothing for it (no run count, status, "last run" or system notice). So a task runs once per tick, also when the instances' schedulers fire a moment apart or, for `@every` schedules, at different phases (each instance counts from its own start).
- Because the tick stays claimed after a quick run, an instance that starts later doesn't run its `RUN_AT_START` tasks again until the interval is nearly over, as long as the instance that claimed the tick keeps running. An instance that shuts down releases its claims, so in a rolling restart the instances that start afterwards run their `RUN_AT_START` tasks again; an instance that dies leaves them until they expire (30 seconds).
- A claim held for hours lives on its renewals. If Redis restarts without persistence, or fails over to a replica that missed the claim (see the failover note above), the claim is gone and another instance can run the task again before its next tick.
- A run started by hand (from Site administration or the admin API) takes only `cron_<task>`: it runs at once unless the task is running on any instance. Then it is not started, and Site administration shows a warning; the API answers `409 Conflict`, or `503 Service Unavailable` when the lock service can't be reached.
- If an instance dies during a run, its locks expire with their lease (30 seconds), and the next tick runs on another instance.
- If the lock service can't be reached, the run is skipped, never run unlocked; the next tick tries again.
- `reload_log_shipping`, `resync_all_sshkeys` and `resync_all_sshprincipals` run on every instance, since they change the instance itself: its log writers, or the `authorized_keys` and `authorized_principals` files on its disk. Run by hand, they update only the instance that serves the request.
- The other tasks assume storage that every instance shares: archives, packages, avatars and the other `[storage]` data must be on shared storage (Azure Blob Storage, or one shared file system), not on each instance's own disk, or a cleanup on one instance misses the files of the others.
- The Status, Last run and Executions columns of the cron task list show the runs of the instance that serves the page. A run on another instance appears only there.

With the default `memory` locks a single instance behaves as before: one scheduled run per tick, and a run by hand never overlaps a running one.

### Limits

Cancelling the work when a lock is lost is cooperative and best-effort. What runs on the cancelled context stops: git commands are killed and database transactions roll back. What doesn't look at it finishes anyway: a directory rename (`os.Rename`) during a transfer, the parts of a conflict check that run without a context, and a push that `git receive-pack` has already accepted. The locks carry no fencing token, so an instance paused for longer than the lease (a long garbage-collection pause, a frozen VM) can overlap with the next holder when it resumes. Together with the Redis failover above, these are the cases where two instances can still run the same change at once.

Instead of fencing tokens, the results that a late write of such a paused holder could set back are compare-and-swap writes:

| Write | Guard |
|---|---|
| code search index status | `UpdateIndexerStatus` stores the indexed commit only `WHERE commit_sha = <the status the run started from>`; a run that loses drops the repository's index, queues a full index (its documents and the other run's may be mixed) and stops at once, writing no branch rows |
| language statistics | the same status check, in the transaction that writes the statistics, which first locks the repository row (`FOR UPDATE`, so two first runs on PostgreSQL or MySQL see each other's status row): a run that loses rolls back and goes back to the queue |
| push mirror sync result | `UpdatePushMirrorSyncResult` writes only `last_update` (never earlier than the stored one, whatever the instance's clock) and `last_error`, `WHERE last_update = <the value read at the start>`; it no longer writes back the whole row, so settings saved during a sync stay |
| live secret scan of an edited issue or comment | the store transaction reads the text's row with a lock (`FOR UPDATE`, so MySQL reads the current row, not the transaction's snapshot; SQLite holds its write lock already) and stores only while its title and body (or the comment) are still what was scanned; a scan of an older version stores nothing and mails nobody, since the edit queued a scan of its own |
| dependency scan, vulnerability rematch, secret scan of code | already conditional (`ReplaceRepoDependenciesIf`, the advisory version check, `secretscan_model.Save` on `version`) |

Idempotent, no compare-and-swap needed: the contributors graph (cached by commit), merge forward (a non-forced push is refused as out of date; a late run can at most add a duplicate comment), container upload versions (unique keys), cron runs, pull request checks and transfers (their effects are git refs and conditional state changes). Left as they are, each fixed by its next event: the pull mirror's `filter_error` and `updated_unix` (the next sync), the Arch package database and Maven metadata (the next upload to the same package, as with two clients uploading at once). The Arch database is rebuilt from the list of every Arch package of the owner, which has no version to compare against; its writes stop when the build loses its lock.

## Work in progress across instances

Unique queues (`[queue] TYPE = redis`, and the in-process channel queue the same way) only drop an item that is already *waiting*: an instance removes the item from the unique set when it takes it, so the same item pushed again while another instance is working on it runs a second time, at once and in parallel. Everything that must not run twice at once therefore takes a lock or claims a row itself, whichever queue brought it. A handler that can't take its lock (busy elsewhere, or the lock service unreachable) mostly hands the item back to the queue instead of waiting or queuing it again at once: the queue pushes it again, after 5 seconds when the whole batch came back, so a long run on one instance doesn't pin the workers of the others. The table lists every guard against duplicate or overlapping work and what makes it hold across instances.

| Guard | Where | Across instances |
|---|---|---|
| merge forward cascade per repository | `services/mergeforward/mergeforward.go:147` | global lock `merge_forward_` (was an in-process mutex map) |
| push mirror sync | `services/mirror/mirror_push.go:165` | global lock `mirror_push_sync_`, never waited for (had no lock) |
| dependency scan and vulnerability rematch | `services/dependency/dependency.go:52`, `services/vulnerability/vulnerability.go:84` | global lock `dependency_scan_` (was an in-process map); without the lock service the item goes back to the queue |
| secret scan of code and text | `services/secretscan/scan.go:146`, `services/secretscan/text.go:196` | global lock `secret_scan_`; a text item that finds it held is queued again later, as before; without the lock service the scan goes back to the queue |
| SAML assertion and logout replay check | `services/auth/source/saml/response.go:148` | global lock `saml_<kind>_…` around the cache check and put (was an in-process mutex); the IDs themselves live in the cache, so use a shared cache (Redis) with several instances |
| daily count of secret alert mails to a poster | `services/mailer/mail_secret_poster.go:157` | global lock `secret_poster_notices_` around the seed and increment of the shared cache counter |
| Bitbucket import into an organization | `services/migrations/bitbucketdc_import.go:161` | global lock `bitbucket_import_` (was an in-process `sync.Map`) |
| container upload version | `services/packages/container/blob.go:124` | global lock `container_upload_` per image (was one in-process mutex for every image) |
| contributors graph generation | `services/repository/contributors_graph.go:90` | global lock `contributor_stats_` (was an in-process pool) |
| code search index update | `modules/indexer/code/indexer.go:54` | global lock `code_indexer_`, never waited for |
| language statistics update | `modules/indexer/stats/db.go:31` | global lock `repo_stats_`, never waited for |
| pull mirror sync | `services/mirror/mirror_pull.go:359` | global lock `mirror_pull_sync_` (#693) |
| pull request test, update, merge, auto merge | `services/pull` (`pull_working_`) | global lock (#693); `prPatchCheckerQueue.Has` (`services/pull/check.go:239`) reads the shared queue |
| repository transfer, move, trash restore; wiki edits | `services/repository`, `services/wiki` | global locks `repo_working_`, `wiki_working_` (#693) |
| scheduled tasks | `services/cron` | global locks `cron_tick_`, `cron_` (#693) |
| repository bundles and restore from them | `services/repobundle` | bundles are written by the cron task `repo_bundles` (its `cron_` locks); a restore fills the target under its write lock `repo_write_` and creates a missing target like any new repository (unique name) |
| off-cluster copies of repository bundles | `services/repobundle` | `TryLock` on `repo_bundle_offcluster_<bundle id>`; a busy copy goes back to the queue, and the row is written only after the copy (a repeated copy is a new blob version) |
| backup policy runs | `services/backup/run.go` | `TryLock` on `backup_policy_<policy id>` for the whole run (a run that finds it held is skipped, `ErrRunning`); the scheduled tick is claimed with `UPDATE backup_policy … WHERE next_run_unix = <read>`, so one instance queues it |
| runner task fetch | `routers/api/actions/runner` | global lock `runner_fetch_` (#693) |
| Maven and Arch package writes | `services/packages` | global locks (#693) |
| webhook delivery | `models/webhook/hooktask.go:189` | database: `UPDATE … WHERE is_delivered = false`, only one instance delivers |
| Actions job pick-up | `services/actions/task.go:633` | database: the job is claimed with `UPDATE … WHERE task_id = 0` |
| merge queue pass | `services/mergequeue/mergequeue.go:83` | the `running` map only merges passes within one instance; across instances the entry state changes are conditional updates and the merge is a push with `--force-with-lease`, so one instance wins |
| trash restore and purge (`LockTrash`) | `services/repository/trash.go:35` | database: conditional `UPDATE` on `trashed_unix` |
| repository archives | `services/repository/archiver/archiver.go:138`, `models/repo/archiver.go:33` | database: unique `(repo_id, type, commit_id)`; `Has` only saves a push. A build abandoned by a dead instance is taken over by one other instance (see below) |
| branch and tag sync, issue indexer, repository statistics, feeds | their queues | idempotent: each run re-reads the database, a second run writes the same result |
| repository migration task | `services/task/migrate.go:49` | database: `ClaimTask` sets the task running with `UPDATE … WHERE status = queued`; a second run of the same queue item finds it running and stops. A migration whose instance died can be retried (see below) |
| vulnerability database update | `models/vulnerability/mirror.go:118` | database: `ClaimEcosystem` is a conditional update |
| "already queued" secret scans | `services/secretscan/secretscan.go:176` | the database `MarkQueueStuck`; the in-process map only remembers when this instance first saw a repository |

Per instance by design, since they limit one instance's own resources or files: the scan slots (`MAX_CONCURRENT_SCANS`) and export slots, the connection test throttle, rate limits and git operation limits, the pack cache's file locks, `authorized_keys` writes (`models/asymkey/ssh_key_authorized_keys.go:47`), log shipping, the SAML metadata cache, the aggregate counts of audit events (each instance writes its own `.aggregated` entry; the first event of a minute and the once-a-day entries are claimed in the shared cache, `audit_model.ClaimShared`, so one instance writes them), the in-process cache's compute lock (`modules/cache/cache.go`: two instances can compute the same value twice; a `Remove` on one instance while another computes leaves a new generation under `<key>:removed`, and the value computed meanwhile is deleted again after its `Put`, so it can't outlive the change) and the cron tasks that run on every instance.

## Recovering from an instance that dies

An instance can die in the middle of its work (a pod is deleted with SIGKILL, its node is lost). What it was doing is picked up again by the others:

- **Redis queue items.** Taking an item from a redis queue doesn't remove it from Redis: one script moves it from the list into the queue's in-flight items with a deadline (`<list>_in_flight_items`, `<list>_in_flight_deadlines`, both with the list's name as their hash tag, so this works on Redis Cluster). The instance forgets it once the handler is done with it, or once every item the handler handed back is queued again; when that push fails the items stay in flight for another instance. While the instance holds an item, waiting for a worker or being handled, it moves the item's deadline on every third of the timeout, so a long handler keeps its item. Deadlines are taken from the Redis server's clock, never an instance's. Every instance, about every 30 seconds while it takes items, puts back the items whose deadline passed, in one atomic script (no lock); in a unique queue an item that is waiting again already is only forgotten, so a reclaim never queues it twice. The deadline is `IN_FLIGHT_TIMEOUT` (default `10m`), set for all queues in `[queue]` or for one in `[queue.<name>]`:

  ```ini
  [queue]
  IN_FLIGHT_TIMEOUT = 10m
  ```

  An item is run again only when its instance stops renewing it for `IN_FLIGHT_TIMEOUT`: it died, or it couldn't reach Redis that long (then the handler can still be running, and runs twice). The handlers that must not overlap are guarded (see the table above), so the second run waits for or skips the first. An item of a dead instance waits until its deadline before another instance runs it, and an item that is queued again but not yet forgotten when its instance dies can run twice. A unique queue keeps its set of waiting items under its old name (`<list>_unique`) on a single Redis server; on Redis Cluster the set is `{<list>}_unique`, in the list's hash slot, so switch an existing installation to Redis Cluster only with empty queues. The in-process `channel` and `level` queues are not shared and keep their items only until their own instance stops.
- **Repository migrations.** A running migration records a heartbeat (`task.updated`) every minute. One whose heartbeat is older than the `task` queue's `IN_FLIGHT_TIMEOUT` plus three minutes counts as abandoned: a retry (`POST <repo>/settings/migrate/retry`; the page offers Retry after Cancel, as before) deletes what it had stored and queues it again. A conditional update (`WHERE status = running AND updated > 0 AND updated < <the cutoff>`) decides which retry takes it over, so only one does; a migration that is still alive keeps its heartbeat and is left alone. A task without any heartbeat (`updated = 0`: running when the instance was upgraded to the version that added it, or run by an older version during a rolling upgrade) never counts as abandoned; recover it with Cancel, then Retry. The run that was taken over stops at its next heartbeat or cancel check (within a minute of resuming) and can no longer set the task's status or messages (those writes match `status = running AND start_time = <its own claim>`), and it checks that claim again just before it removes the repository's directories. A run that was only paused (not dead) can still, in the short time between resuming and that check, write to or clear the repository: if the result of a retried migration looks wrong, retry it again.
- **Repository archives.** An archive whose build started more than the `repo-archive` queue's `IN_FLIGHT_TIMEOUT` ago and is still "generating" counts as abandoned: the next download request (or the queue item, reclaimed after the same time) builds it again. A conditional update of the row's start time decides which instance takes it over, so only one does; a build that is merely slow and goes past the timeout can run twice, and both write the same file.
