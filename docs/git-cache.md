# Pack cache for clones and fetches

When many clients clone or fetch the same repository at once (a CI fleet starting, a wave of new team members), each request normally runs its own `git pack-objects` and builds the same pack. With `[git.cache]` on, gitdepo builds a pack once and serves it to every identical request, from local disk, like Bitbucket Data Center's SCM cache and GitLab's pack-objects cache ([#570](https://github.com/InfiniteDepo/gitdepo/issues/570), [#662](https://github.com/InfiniteDepo/gitdepo/issues/662)).

## Settings

```ini
[git.cache]
ENABLED = true
; on local disk: a local SSD, or a pod's emptyDir. Relative paths are under APP_DATA_PATH.
PATH = /var/cache/gitdepo/git
; least recently used packs are removed above this; a larger pack is served but not kept
MAX_SIZE = 10 GiB
; packs unused for longer are removed
MAX_AGE = 24h
```

The cache is off by default. It needs `flock(2)`, so it stays off on Windows.

## How it works

- gitdepo checks the caller's permission first, then starts `git upload-pack` with `uploadpack.packObjectsHook` set to `gitea-hook hook pack-objects` (the small hook binary, or `gitea hook pack-objects` without it). git reads that setting only from the command line or environment, never from a repository's config, and gitdepo sets it only for the upload-pack runs it starts for HTTP and SSH clients.
- A cached pack is keyed by the request (pack-objects' arguments, the wants, haves, shallow and filter lines, and the capabilities that turn into arguments), the repository's directory and its state: every ref (`git for-each-ref`) and the names of its packs. Any push, ref update or repack makes new keys, so an old pack is never served.
- The first request of a key builds the pack into `<key>.tmp` while holding `<key>.lock`. Identical requests that arrive meanwhile read the file as it grows. The file is synced and renamed to `<key>.pack` only when pack-objects succeeded.
- Later requests read `<key>.pack` from disk. Its modification time is its last use: the eviction after each build removes packs unused for `MAX_AGE`, then the least recently used ones until the cache is under `MAX_SIZE`.
- Each node keeps its own cache in `PATH/<repository ID>/`; nothing is shared between nodes or pods. The directory is only written and read by the hook, mode 0700, and never served over HTTP.

## Crashes and restarts

- A build that is killed leaves only a `.tmp` file, which is never served. Its lock is released with the process, so the next identical request builds the pack again, and the eviction (at every start of the server and after each build) removes the leftover.
- A request that was reading along with a build that failed gets an error once it has sent part of the pack (git reports it and the client can retry); if it hadn't sent anything yet, it builds the pack itself.
- A pack is synced before it is renamed into place, so the packs left from before a restart are complete and are served.

## Metrics

With `[metrics] ENABLED`, `/metrics` shows this node's cache:

| Metric | Meaning |
|---|---|
| `gitea_git_cache_hits_total` | packs served from the cache, or from an identical build in progress |
| `gitea_git_cache_misses_total` | packs built because nothing matched |
| `gitea_git_cache_evictions_total` | packs removed for `MAX_SIZE` or `MAX_AGE` |
| `gitea_git_cache_bytes` | size of the cached packs |
| `gitea_git_cache_entries` | number of cached packs |

## Purging

```sh
gitea admin git-cache purge                       # every cached pack of this node
gitea admin git-cache purge --repo owner/repo     # one repository (owner/project/repo in a project)
```

Run it on each node (each pod). Builds in progress are left alone: they are of the repository's current state. A purge is never needed for correctness, since any change to the repository gives new keys.

## Repacking

The cache helps identical requests; bitmaps and commit-graphs make every clone cheaper. gitdepo sets `gc.writeCommitGraph` and `fetch.writeCommitGraph`, writes a multi-pack-index bitmap when it imports a repository ([#584](https://github.com/InfiniteDepo/gitdepo/pull/584)), and git writes a bitmap when `git gc` repacks a repository into one pack (gitdepo's repositories are bare, where that is git's default). The `gc --auto` after a push only repacks incrementally, so enable the periodic gc on clone-heavy instances:

```ini
[cron.git_gc_repos]
ENABLED = true
SCHEDULE = @every 72h
```

## Measured

32 identical full clones at once of a 144 MiB repository (240,000 objects, 31 refs), on one machine with 32 cores, measured at the server: `git upload-pack --stateless-rpc` as the HTTP handler runs it, with the pack discarded, so the clients' own work doesn't count. Three rounds each, on 2026-12-22:

| | Clones per second |
|---|---|
| Cache off | 16.5 to 16.6 |
| Cache on, empty (one build, 31 requests reading along) | 39.8 |
| Cache on, pack on disk | 129 to 161 |

The repository's pack was fresh, so pack-objects reused its deltas (0.7 s of CPU per clone); repositories with many small packs and no bitmap cost more per build and gain more.
