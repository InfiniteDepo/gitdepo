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
; local is the only provider for now
STORAGE_PROVIDER = local
; default: ROOT/.shares, on the repository volume
STORAGE_SHARES_ROOT =
```

The layout only decides where a **new** repository goes. A repository keeps the location recorded for it, so switching the layout moves nothing, and an installation can hold repositories of both layouts. An upgrade records every existing repository at the place it already has (the legacy share and `<owner>/[<project>/]<name>.git`), so nothing moves either.

A recorded location that gitdepo never writes (a share other than lowercase letters, digits and dashes, or a folder that isn't a clean relative path ending in `.git`) is never used: the repository reads as missing and deleting it removes no files. A creation that fails after making its directory removes that directory again.

An adopted repository (Site administration → Unadopted repositories) is always recorded in the legacy layout, since its files are already there.

## Renames and moves

- **by-id:** renaming a repository, its owner (user or organization) or its project only changes the database; the data never moves. A transfer to another owner and a move into or out of a project keep the repository where it is too: its location stays recorded, so it keeps working from its old share. Moving them to the share of their new owner or project is a [move](#moving-a-repository-to-another-share). A project that moves to another organization keeps its `p-<project id>` share with the local provider, so its repositories stay where they are. A provider that places shares by organization (for example one storage account per organization) answers yes to `ProjectShareFollowsOwner`: the project then gets the share `p-<project id>-o<organization id>`, new repositories of the project go there at once, and every existing repository of the project (not trashed ones, nor legacy-layout ones) gets a move there, which waits for a slot (state *Waiting*). At most `[repository] STORAGE_PROJECT_MOVE_CONCURRENCY` (default 2) of these copy at once, and with `STORAGE_PROJECT_MOVE_BANDWIDTH` (bytes per second, e.g. `50MB`) none starts while the copies of the last hour exceed an hour of it, a rough cap that errs on the slow side (a move that ran into the last hour counts with everything it copied). They start after the project's move, after each one ends and from the cron task `repo_moves`; *Site administration → Storage → Moves* filtered by the project (`?project=<id>`, linked from the confirmation) shows their progress, and a waiting move can be cancelled like any other. A repository that leaves the project before its move copies (moved to the organization's root or another project, transferred, put in the trash), or whose project moved on meanwhile, has its move cancelled with the reason. The repositories keep working from their old share meanwhile.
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

Further providers (one Azure Files share per project) come in later steps of #651.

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
