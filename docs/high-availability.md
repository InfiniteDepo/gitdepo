# High availability: several active instances

gitdepo is being made to run as several active, interchangeable instances (pods) behind one load balancer, sharing one database, one Redis and one repository volume ([#23](https://github.com/InfiniteDepo/gitdepo/issues/23)). This page lists what is in place so far.

## Locks across instances (`[global_lock]`)

Some changes must never run twice at once for the same object, because they work on one git repository or one set of rows. gitdepo takes a lock for each of them:

| Lock | Held while |
|---|---|
| `pull_working_<pull request ID>` | a pull request is created, updated, retargeted, merged (also by the merge queue or by hand) or checked for conflicts |
| `repo_working_<repository ID>`, `repo_working_group-<project ID>` | a repository is transferred, moved between projects or restored from the trash, and a project is renamed |
| `wiki_working_<repository ID>` | a wiki page is edited or deleted |
| `mirror_pull_sync_<repository ID>` | a pull mirror is synced (its repack and prune must not overlap a fetch) |
| `runner_fetch_<runner ID>_<request key>` | an Actions runner fetches tasks with a request key |
| `maven_upload_<package>`, `pkg_<owner>_arch_pkg_<group>`, `pkg_<owner>_arch_db_<group>` | a Maven file is uploaded, an Arch package is pushed or removed and its database rebuilt |

```ini
[global_lock]
; memory (default): the locks hold within one process, enough for a single instance.
; redis: the locks hold across every instance using the same Redis. Required for several instances.
SERVICE_TYPE = redis
SERVICE_CONN_STR = redis://redis.example.internal:6379/0
```

`SERVICE_CONN_STR` takes the same forms as `[queue] CONN_STR` (`rediss://`, `redis+sentinel://`, `redis+cluster://`).

How the Redis locks behave:

- A lock is a Redis key `gitdepo:globallock:<lock>` set with `SET NX PX` to a random token, with a 30 second lease.
- The holder renews the lease every 10 seconds, so a long merge or transfer keeps its lock. If an instance dies, its locks are free again within 30 seconds.
- Renewal and release only touch the key while it still holds the holder's token, so an instance never removes or extends another instance's lock.
- If the lock can't be renewed (Redis unreachable for most of a lease, or the key taken over), the work under it is cancelled, so it stops before another instance can start the same change.
- An instance waiting for a lock asks again every 100 ms until it gets it or its request ends. For a pull request merge, the second request then sees that the pull request is already merged and is refused.

Locks that stay within one instance, and why that is safe:

- the trash (`LockTrash`): restore and purge already claim a row with a conditional `UPDATE` on `trashed_unix`, so only one instance wins;
- merge forward cascades, secret scans and dependency scans of a repository: they come from queues, and moving queue items and in-progress state across instances is the next step of #23;
- in-process caches (`modules/cache`, the contributors graph): two instances can at most compute the same value twice.
