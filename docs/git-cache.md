# Pack cache for clones and fetches

When many clients clone or fetch the same repository at once (a CI fleet starting, a wave of new team members), each request normally runs its own `git pack-objects` and builds the same pack. With `[git.cache]` on, gitdepo builds a pack once and serves it to every identical request, from local disk, like Bitbucket Data Center's SCM cache and GitLab's pack-objects cache ([#570](https://github.com/InfiniteDepo/gitdepo/issues/570), [#662](https://github.com/InfiniteDepo/gitdepo/issues/662)).

## Settings

```ini
[git.cache]
ENABLED = true
; on local disk apart from the repositories: a local SSD, or a pod's emptyDir. Relative paths are under APP_DATA_PATH.
PATH = /var/cache/gitdepo/git
; least recently used packs are removed above this; a larger pack is served but not kept
MAX_SIZE = 10 GiB
; packs unused for longer are removed
MAX_AGE = 24h
```

The cache is off by default. It needs `flock(2)`, so it stays off on Windows.

## How it works

- gitdepo checks the caller's permission first, then starts `git upload-pack` with `uploadpack.packObjectsHook` set to the script `hooks/pack-objects-hook` in gitdepo's git home, which runs `gitea-hook hook pack-objects` (the small hook binary, or `gitea hook pack-objects` without it). The server writes the script at start, with the other hook scripts, after it checked which hook binary to use, so `serv` (started for every SSH request) doesn't check it again. git reads `uploadpack.packObjectsHook` only from the command line or environment, never from a repository's config, and gitdepo sets it only for the upload-pack runs it starts for HTTP and SSH clients.
- A cached pack is keyed by the request (pack-objects' arguments, the wants, haves, shallow and filter lines, and the capabilities that turn into arguments), the repository's directory and its state: every ref (`git for-each-ref`) and the names of its packs. Any push, ref update or repack makes new keys, so an old pack is never served.
- The first request of a key starts a builder, a process of its own session, which runs pack-objects in its own process group and writes the pack only to `<key>.tmp` while holding `<key>.lock`. Every request of the key, the first one included, reads the file as it grows and sends it to its own client, so a slow client only slows itself, and a client that goes away (its upload-pack's process group gets a signal) doesn't stop the build for the others.
- Each request reading a key holds a shared lock on `<key>.readers`. When no request reads a build any more, the builder stops pack-objects and drops the file.
- The file's mode records how the build ended, on the file itself, so a request that has it open learns it even after the file was renamed, removed or evicted: 0400 when the pack is complete, 0200 when the build was given up (pack-objects failed, the cache disk refused a write, nobody read it any more). A request that hasn't sent anything yet runs pack-objects itself when a build is given up.
- A complete pack is synced and renamed to `<key>.pack`, unless it is larger than `MAX_SIZE`: then it is served to the requests reading it and removed afterwards.
- Each node runs at most as many builds at once as it has CPUs (`GOMAXPROCS`). A request beyond that runs pack-objects itself, uncached, as without the cache.
- A build is admitted under one lock per node with an estimate of its size: the repository's objects, packed and loose, which is about a full clone's pack and more than any fetch's. The estimate is recorded with the build and, on Linux, allocated on its file (`fallocate`) before pack-objects starts, so builds that start at once count each other and a disk without room refuses the build before any byte is sent. A build in progress counts as the larger of its estimate and its size.
- No build starts when its estimate is larger than `MAX_SIZE` (it wouldn't be kept), when the cache disk wouldn't keep max(1 GiB, `MAX_SIZE`/10) free besides it and the builds in progress, for a minute after a build could not write to the disk (`PATH/nospace`), or while the packs, the builds in progress and it would take more than `MAX_SIZE` after an eviction. These requests run uncached, so a full cache disk or a repository too large for it never fails a clone that would work without the cache; only the requests reading a build when the disk fills against the estimate fail (git reports it and the client can retry).
- Later requests read `<key>.pack` from disk. Its modification time is its last use. The eviction, at the server's start and every minute after, after each build (complete or not), and on hits at most once a minute, removes packs unused for `MAX_AGE`, then the least recently used ones until the packs and the builds in progress together are under `MAX_SIZE` (with room for the build being admitted); a build in progress is never removed, so the disk holds about `MAX_SIZE`, plus what builds write beyond their estimates.
- Each node keeps its own cache in `PATH/<repository ID>/`; nothing is shared between nodes or pods. The directory is only written and read by the hook, mode 0700, and never served over HTTP. Put `PATH` on local disk, apart from the repositories, so a full cache disk can't stop pushes.
- Deleting, transferring, renaming or moving a repository (or renaming its project or its owner) removes its cached packs and its directory on the node that handles the request (the repository's directory is part of the key). Other nodes' packs of it are never served again and age out.

## Processes and diagnostics

- The builder is a detached process: when the request that started it ends, it is reparented to the container's or system's init, which must reap it. gitdepo's images run one (s6 in the root image, dumb-init in the rootless one); a container of your own needs an init too (`docker run --init`, `tini`), or finished builders stay as zombies.
- On Linux, pack-objects gets SIGKILL when its builder dies, so a killed builder leaves no pack-objects running.
- `hook pack-objects` writes only the pack to stdout; its log and errors go to stderr, which git passes to the client. It loads no config (the server passes its settings), so a config problem can't reach stdout. A builder's stderr (pack-objects' messages, write errors) goes to `PATH/builder.log`, moved to `builder.log.1` once it exceeds 1 MiB.

## Crashes and restarts

- The build file is made mode 0600 whatever the umask, so a umask can't make a build in progress look complete.
- A builder that is killed leaves only a `.tmp` file, which is never served. Its lock is released with the process, so requests reading along see the build ended without a complete pack; the next identical request builds the pack again, and the eviction removes the leftover.
- A request that was reading along with a build that failed gets an error once it has sent part of the pack (git reports it and the client can retry); if it hadn't sent anything yet, it runs pack-objects itself.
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

Run it on each node (each pod). Builds in progress are left alone: they are of the repository's current state. A purge only removes files, so it can run as another OS user than the server. It is never needed for correctness, since any change to the repository gives new keys.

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
| Cache off | 15.9 to 16.6 |
| Cache on, empty (one build, 31 requests reading along) | 36 to 40 |
| Cache on, pack on disk | 113 to 161 |

The repository's pack was fresh, so pack-objects reused its deltas (0.7 s of CPU per clone); repositories with many small packs and no bitmap cost more per build and gain more.
