# Git pods (Kubernetes)

With Git pods, git over HTTP and SSH of a repository, and the heaviest git work of the main instances for it (archive builds, raw diffs and patches, raw files), run in a pod of its own for the repository's share (a project's share by default, and with `[git_pods] SHARE_KINDS` also an organization's direct share and personal shares, see [share kinds](#share-kinds)), instead of in the main instances ([#651](https://github.com/InfiniteDepo/gitdepo/issues/651)). The first slice made the pods, how the main instances route to them, and the controller that keeps them; the second scales idle pods to zero, wakes them on demand and adds an optional autoscaler; the third routes git over SSH; the fourth adds the other kinds of shares; the fifth moves the first of the main instances' own git operations. Everything is off by default; with it off, git runs in the main instances as before.

## What runs where

- **Main instances** still authenticate and authorize every git request, take the repository's locks (`repo_write_<id>`, see [high-availability.md](high-availability.md)), check quotas, rate limits and the git operation slots, and record the audit entries. For a repository on a routed share (a project share `p-<project id>` or `p-<project id>-o<org id>`, and with `SHARE_KINDS` an organization's direct share `o-<org id>-direct` or a personal share `u-<user id>`, see [storage-layout.md](storage-layout.md)), they then send the git service (`upload-pack` or `receive-pack`, the ref advertisement and the request) to the Git pod of that share and copy its answer back. Git over SSH goes there too, see [below](#git-over-ssh). Repositories on the legacy share and on shares of a kind not in `SHARE_KINDS` are served by the main instances.
- **A Git pod** (`gitdepo git-pod --share p-12`, or `o-3-direct`, `u-7`) mounts its share only, at the same path the main instances have it (`STORAGE_SHARES_ROOT/<share>`), and runs `git upload-pack`/`receive-pack --stateless-rpc` there, and the main instances' typed operations (see [the main instances' git work](#the-main-instances-git-work)). It has no database: the hooks git runs (pre-receive, post-receive, proc-receive, push-audit) call the internal API on the pod's own socket (`[server] INTERNAL_LISTENER_PATH`), and the pod relays each call to the main instances (`[git_pods] MAIN_URL` + `/api/git-pod/internal/…`).
- **The controller** runs in every main instance, and is active in one of them, the holder of the global lock `git_pods_controller` (with `[global_lock] SERVICE_TYPE = redis` across instances). The others try again every 5 seconds, so when the leader stops or loses the lock another instance takes over within seconds. Every `RECONCILE_INTERVAL` (default 30 s) it applies, for each share of a routed kind that a repository is on (trashed ones included) or that a running [move](storage-layout.md#moving-a-repository-to-another-share) copies to:
  - a Secret `<INSTANCE>-git-p-12` with the share's own key (key `SHARE_KEY`, see [tokens](#tokens));
  - a PVC `<INSTANCE>-git-p-12`, `ReadWriteMany`, of `STORAGE_CLASS` or, with `PERSISTENT_VOLUMES`, bound to a PersistentVolume the operator created (see [pre-created volumes](#pre-created-persistentvolumes));
  - a Deployment `<INSTANCE>-git-p-12` of `MIN_REPLICAS` Git pods (rolling updates start the new pod before stopping the old one), scaled to zero while the share is idle (see [scale to zero](#scale-to-zero-and-wake));
  - a Service `<INSTANCE>-git-p-12` (ClusterIP).

  Every name starts with `INSTANCE` (at most 16 characters, so the longest share still gives a 63-character Service name), so the controller never takes over another object of the namespace.

  Git goes to a share's pod only once the controller made it (the table `git_pod_share`, state `ready`); until then, and for a share without its volume, the main instances run git on their own mount of the share, as with Git pods off.

  It deletes the Deployment, Service and Secret of a share no repository is on any more (the last one moved out, or the project or owner deleted: a deleted user's or organization's repositories go with it, and their share's objects with them), and its PVC once the share also keeps no old copy of a moved repository (`repo_move.retain_until`). A project moved to another organization therefore gets the pods of its new share as soon as its first repository's move starts, and keeps those of the old share until the last repository has switched. An object is deleted only after it was unwanted in 3 reconciles in a row over at least 10 minutes, and the moves are read before the repositories, so a share that looks unwanted for a moment (a read racing a switch) keeps its pods and volume; a new leader starts that wait again. If applying one share fails, the others are still applied, but nothing is recorded or deleted in that reconcile.

  **Use `reclaimPolicy: Retain`** for the StorageClass (the example classes and the printed PVs do): with `Delete`, deleting a PVC deletes the project's data on the storage. It uses server-side apply, so it repairs objects changed by hand; it only lists and deletes objects with its labels (`app.kubernetes.io/managed-by: gitdepo`, `app.kubernetes.io/instance: <INSTANCE>`, `app.kubernetes.io/name: gitdepo-git-pod`).

## Scale to zero and wake

A share's Git pods are scaled to zero replicas after `[git_pods] IDLE_TIMEOUT` (default `2h`, `0` = never) without git traffic, and the next git request wakes them. The Deployment, Service, Secret and PVC stay; only the pods go.

- **Activity.** Every git request routed to a share writes `git_pod_share.last_activity` before it reads the share's state, at most once a minute per share and instance, and every instance rewrites it about once a minute for each share with a request still in flight (a long clone or push). The write and the scale-down are both conditional UPDATEs of the same row, so a request that recorded its activity first is never scaled down under it, and one that comes after sees the share scaled to zero and wakes it.
- **Scale-down** (the controller, in each reconcile): a share that is `ready` (or `waking`) and whose last activity *and* last state change are older than `IDLE_TIMEOUT` (or its project's own idle time) goes to `scaled_to_zero`, its autoscaler and budget are deleted, then its Deployment is scaled to 0. Never for a share with an active [move](storage-layout.md#moving-a-repository-to-another-share) (as source or target), nor for a project pinned warm.
- **Wake** (any main instance, on the request): it moves the share from `scaled_to_zero` to `waking`, scales the Deployment to `MIN_REPLICAS` through the `deployments/scale` subresource, and waits up to `[git_pods] WAKE_TIMEOUT` (default `60s`) until the share's Service answers `/healthz` (the Service only sends to ready pods), then records `ready` and sends git there. The wake happens before the request takes a git operation slot or a lock, and before anything reads the request body. Concurrent requests in one instance share one wake; across instances, a request finding the share `waking` scales it again (a no-op unless the instance that woke it stopped first) and waits for the same pod. A pod that isn't ready in time answers `503` with `Retry-After: 10` and the usual "starting" message; the share stays `waking`, so the next request waits for the same pod, and the controller records `ready` once the Deployment reports a ready pod. A share left `waking` with no traffic is scaled down again after `IDLE_TIMEOUT`. The wake runs only after the request passed the repository's permission check (an anonymous request to a private repository wakes nothing), but anyone may read a public repository, so wakes are limited: a share already `waking` is scaled up again at most once a minute across all instances (requests in between wait for the pending wake), and an instance lets at most 256 requests wait for wakes at once, at most 32 of them for one share (so a share whose pod doesn't start can't hold up the others); any more answer `503` at once. A scale-up the API server refuses puts the share's state back, so the next request tries again at once. A share whose last activity is unknown (a row from before this setting existed) gets the current time instead of being scaled down.
- **Every instance scales directly.** The instances all run with the controller's service account and Role, so a non-leader doesn't need to ask the leader (that would add a round trip or a poll to every wake). Every change of a share's replicas and state, by a waker or by the controller, holds the global lock `git_pod_scale_<share>`, and the controller decides from the row as stored under that lock, so a wake and a scale-down never interleave.
- **Replicas belong to the scale subresource.** The Deployment the controller applies has no `replicas`: they are written only through `deployments/scale` (field manager `gitdepo-scale`) or by the autoscaler, so a reconcile never undoes a wake or the autoscaler. The controller repairs replicas that disagree with the state (scaled to zero: 0; running: `MIN_REPLICAS`, or at least that with the autoscaler).
- **Pinned warm.** A site admin can keep a project's Git pods running (*Site administration → Storage*, "Keep running"; recorded in the audit log as `admin.git_pod.pinned`/`unpinned`). The flag is on the project (`repo_group.git_pod_warm`), so it covers every share of the project (also its old share during a move to another organization). Pinning a project that is scaled to zero wakes it in the next reconcile.
- **Idle time per project.** A site admin can give a project an idle time of its own instead of `IDLE_TIMEOUT` (*Site administration → Storage*, "Idle time": a duration such as `8h`, at least `10m` because git requests in flight record their activity about once a minute; empty = the site's `IDLE_TIMEOUT`; recorded in the audit log as `admin.git_pod.idle_timeout_changed` with the old and new value in seconds). Like the pin it is on the project (`repo_group.git_pod_idle_timeout`, seconds, `0` = the site's), so it covers every share of the project, also its old share during a move to another organization, and the controller reads it in every reconcile: a shorter value takes effect in the next one. It also applies when `IDLE_TIMEOUT = 0`. A pinned project is never scaled to zero whatever its idle time. The page shows the idle time that applies to each share and whether it is the project's or the site's. With shared pods (later) the same setting is meant to say how long a project's copies stay on a pod's disk without git traffic.

*Site administration → Storage* lists every share with its state (running, scaled to zero, waking, no volume), its project or owner, its last git activity, the pin and the idle time that applies (the project's own or the site's; set per project only).

## Share kinds

`[git_pods] SHARE_KINDS` (Helm `gitPods.shareKinds`) lists the kinds of shares that get Git pods: `project` (the default, and the only kind before this setting existed), `org_direct` and `personal`. Turning a kind on makes the controller create the objects of each of its shares in the next reconcile; until a share's pods are ready, git keeps running on the main instances. Turning a kind off sends its git back to the main instances at once, and the controller deletes its pods, Services and Secrets after the usual grace. It keeps the PVC of every share that still holds repositories or kept copies, whatever its kind, so turning the kind on again reuses the same volume (with `PERSISTENT_VOLUMES` the PV stays bound to it).

- **`org_direct`**: one share per organization with repositories outside its projects (`o-<org id>-direct`). Pods, idle timeout and autoscaling work as for a project share; it can't be pinned warm (the pin is a project's), so it uses `IDLE_TIMEOUT`. A repository [moved](storage-layout.md#moving-a-repository-to-another-share) between a project share and the direct share switches pods like a project move: the target's pods are made as soon as the move starts, and the source's go once no repository and no kept copy is left on it.
- **`personal`**: one share per user with repositories (`u-<user id>`). An installation can have many, each with its own Deployment, Service, Secret and PVC (and a PV with `PERSISTENT_VOLUMES`), so they rely on scale to zero: they are scaled to zero after `PERSONAL_IDLE_TIMEOUT` (default `15m`) instead of `IDLE_TIMEOUT`, and can't be pinned. Expect the wake delay on a user's first git request after a pause, and the objects to count against the namespace's quotas. Leave it off unless one pod per user is wanted. Every reconcile applies about four objects per share (PVC, Secret, Deployment, Service) to the API server, so with thousands of personal shares raise `RECONCILE_INTERVAL` (for example to `5m`); a share whose apply fails keeps its state and objects and doesn't hold up the others.

The chart's admission policy allows creating and changing only the objects of the kinds in `gitPods.shareKinds`, so turn a kind on in the chart (not only in `app.ini`). It allows deleting the objects of every kind, so the controller can still remove the pods of a kind taken off the list.

## Git over SSH

Both SSH paths run `gitdepo serv` (the built-in server starts it for each session, OpenSSH through `authorized_keys`), so both are routed the same way, in `serv` and the main instance it talks to:

1. `serv` asks the main instance about the command as before (`/api/internal/serv/command/…`): the key, deploy key, permission, rate limit, 2FA and IP checks are unchanged. Only once they all passed, and only for `git-upload-pack`, `git-receive-pack` and `git-upload-archive` on a routed share (never `git-lfs-authenticate`), the main instance records the share's activity and wakes its Git pods if they were scaled to zero, as for HTTP (same wait, same limits; a pod that doesn't start in time is refused with the same "starting" message, which git shows). A key that may not run the command wakes nothing. While Git pods are on, `serv` waits for this answer up to `[git_pods] WAKE_TIMEOUT` plus 30 seconds (at least the usual minute of an internal request).
2. `serv` takes the git operation slot and, for a push, the repository's write lock, as before.
3. Instead of running git itself, `serv` sends the SSH session's stdin to the main instance (`POST /api/internal/serv/git-pod/<repo id>`, on its internal socket) and copies the answer to the session's stdout. The main instance looks up where the repository is now, records the activity again and counts the request as in flight for as long as it runs (so a long clone or push is never scaled down under it), and sends it to the share's Git pod (`POST /ssh`) with a token for that repository folder and an SSH service (`ssh-upload-pack`, `ssh-receive-pack`, `ssh-upload-archive`: an HTTP token is never good for SSH, nor the other way round), signed and single-use like the HTTP ones. The hook variables `serv` sets (pusher, key, deploy key, audit credential, `GIT_PROTOCOL`) are forwarded as for HTTP, so the hooks in the pod (relayed to the main instances) decide exactly as they do for a push over HTTP.
4. The Git pod runs `git upload-pack|receive-pack|upload-archive <repository>`, not stateless: the request body is git's stdin and git's output streams back at once (HTTP/1.1 in both directions, each write sent immediately), so the protocol's turns, protocol v2 (`GIT_PROTOCOL`) and `git archive --remote` work. Like `serv`, the pod gives `upload-pack` no `--timeout`, so an idle SSH client is cut off the same way on both paths. When git ends, the answer ends with git's exit code and the last 16 KiB of its stderr as trailers. Hook output and progress travel on git's side band in stdout as they come; git's own stderr reaches the client when git ends, and a non-zero exit fails `serv` with the same message as a local git failure.

If the share isn't routed or has no Git pods by the time `serv` sends the session (the controller removed them, the volume is missing), the main instance answers before reading anything of it and `serv` runs git on its own mount as before. Ending the SSH session ends `serv`'s request, which ends the main instance's request to the pod and stops git there; note that, unlike git run by `serv` itself, a push whose client goes away stops in the pod too (its hooks with it).

## Autoscaling and disruption budgets

`[git_pods] MIN_REPLICAS` (default 1; Helm `gitPods.minReplicas`) is how many Git pods a share runs while it isn't scaled to zero. Every pod of a share serves every repository on it, so with 2 or more no repository depends on one pod: the pods prefer different zones, then different nodes (`topologySpreadConstraints`, `ScheduleAnyway`; its `matchLabelKeys` needs Kubernetes 1.27 or later), and a PodDisruptionBudget (`maxUnavailable: 1`) keeps all but one through a drain. A request running on a pod that is killed fails and the client retries; new requests go to the other pods. An idle share still scales to zero: pin a project warm, or set `IDLE_TIMEOUT = 0`, where the wake delay isn't acceptable.

With `[git_pods] AUTOSCALE_MAX_REPLICAS` of 2 or more (off by default; Helm `gitPods.autoscale.maxReplicas`), each running share gets a HorizontalPodAutoscaler `<INSTANCE>-git-<share>` (`autoscaling/v2`, from `MIN_REPLICAS` to that many pods at `AUTOSCALE_CPU_PERCENT`, default 80, of the container's CPU request; it needs the metrics API, e.g. metrics-server, and a CPU request in `RESOURCES`), and, while the Deployment has more than one replica, a PodDisruptionBudget with `maxUnavailable: 1`, so a drain keeps all but one pod.

An autoscaler with `minReplicas: 1` leaves a Deployment that is at 0 replicas alone (Kubernetes disables autoscaling for a target scaled to zero), but it could race the scale-down: it reads the replicas, the controller scales to 0, the autoscaler writes its own count back. So the controller deletes a share's autoscaler and budget before it scales the share to zero, keeps none while the share is scaled to zero or waking, and creates them again in the first reconcile after the share is ready. They are deleted at once (no grace) when they are no longer wanted, including when autoscaling is turned off; the share is then scaled back to `MIN_REPLICAS` pods.

## The main instances' git work

Besides git over HTTP and SSH, the main instances run git themselves for every page, download and change. This is where the work for a repository on a routed share (of a kind in `SHARE_KINDS`, see [share kinds](#share-kinds)) goes, and what is moved to its Git pod so far. A repository on a share of a kind that isn't routed keeps all of it in the main instances.

### What the main instances run

| Work | Cost | Writes | Where |
| --- | --- | --- | --- |
| Archive builds (zip, tar.gz, bundle) | very high: compresses a whole tree, a bundle packs the whole history | no (only the archive storage) | **Git pod** |
| Raw `.diff`/`.patch` of a commit (web and API) and of a pull request (web and API) | high on large commits and pull requests, unbounded output | no | **Git pod** |
| Raw and media files by branch, tag or commit (web and API, so also the MCP tool that reads files) | low per request, many requests | no | **Git pod**, one operation per file; the commit of a branch or tag comes from the database ([below](#file-apis-without-the-repository-open)) |
| Folder and file pages: the file list, the last commit of each entry and the README (repository home, folders, the list's later load of missing commits); a file's page with its last commit, attributes and content | low to medium per request (a walk of the history for the last commits), many requests | no | **Git pod**, one operation per page ([below](#folder-and-file-pages); finding the commit a branch or tag names and the rest of the page are still the main instance's) |
| The contents, blob and tree APIs (`/contents`, `/git/blobs`, `/git/trees`; so also the MCP tools that list and read files, and the web editor's file tree) | low to medium per request (the contents of a folder walk the history for the last commit of each entry) | no | **Git pod**, one operation per request, one per blob of a batch ([below](#the-contents-blob-and-tree-apis)); the commit of a branch or tag comes from the database ([below](#file-apis-without-the-repository-open)) |
| The Bitbucket-compatible browse API (`/rest/api/1.0/…/browse`, `/files`, `/raw`, and the line count a pull request comment's anchor is checked against) | low per request, many requests | no | **Git pod**, one operation per request ([below](#the-contents-blob-and-tree-apis); finding the commit a branch or tag names is still the main instance's) |
| The settings files of a repository: the funding file behind the sponsor button, `.editorconfig`, the issue and pull request templates and the issue config (web and API) | low per request (`cat-file --batch`), on almost every page | no | **Git pod**, one operation for all of a kind, kept until the next push ([below](#settings-files)) |
| Rendered files in a frame (`/render/`), the file list of "find a file", the code of a link to lines of a file ("Show code") and profile READMEs | low per request (`cat-file --batch`, `ls-tree`), many requests | no | **Git pod**, one operation each ([below](#rendered-files-file-lists-previews-and-profile-readmes)) |
| Commit links in rendered text (which words of a comment, a description or a commit message are commits of the repository) and the LFS locks page | low per request (`cat-file --batch-check`, `check-attr`), many requests | no | **Git pod**, one operation per page ([below](#commit-links-and-the-lfs-locks-page)) |
| Rendered diffs (commit, compare, pull request files) | high: the diff engine reads every file; the parsing and highlighting are CPU in the main instance either way | no | main instance until [#813](https://github.com/InfiniteDepo/gitdepo/issues/813) |
| Blame (the page and `GET /blame/{path}` of the API) | medium to high: `git blame` walks the history of the file | no | **Git pod**, one operation per request ([below](#blame); finding the commit a branch or tag names, the users, highlighting and HTML are still the main instance's) |
| Commit lists: the commits page of a branch, tag or commit, the history of a file, the search in commits, and `GET /commits` of the API | medium to high (`git log`/`rev-list` over long histories; the API's numbers of lines and files are a diff per commit) | no | **Git pod**, one operation per request ([below](#commit-lists)) |
| Branch and tag lists, the commit graph, release notes, signature checks | medium to high (`git log`/`rev-list` over long histories) | no | main instance until [#812](https://github.com/InfiniteDepo/gitdepo/issues/812) |
| What pull requests read: merge base, changed files, code owners, rules files, review staleness, commit statuses | medium to high (`git log`/`rev-list` over long histories) | no | main instance until [#814](https://github.com/InfiniteDepo/gitdepo/issues/814) |
| Language stats, code search and its indexing, secret, dependency and code scans, Actions workflow files | medium to high (`git log`/`rev-list` over long histories) | no | main instance until [#815](https://github.com/InfiniteDepo/gitdepo/issues/815) |
| Branch checks of a push (pre-receive: push rules, protected branches) | low to high, by the size of the push | no | main instance, or with `[git_pods] PUSH_FACTS` the hook in the **Git pod** ([below](#checks-of-a-push)) |
| `refs/for/` pushes (proc-receive), the merge forward step of the main instance's own pushes, and what follows a push (post-receive, webhook payloads) | low to high, by the size of the push | no | main instance until [#800](https://github.com/InfiniteDepo/gitdepo/issues/800) |
| Merges, rebases, squashes, conflict checks (`TestPullRequest`), merge queue, merge forward, commit signing | high: temporary clones, `merge-tree` | yes | main instance until [#801](https://github.com/InfiniteDepo/gitdepo/issues/801) |
| Branch, tag and default branch changes, git hooks | low to medium | yes | main instance until [#816](https://github.com/InfiniteDepo/gitdepo/issues/816) |
| Web and API edits, uploads, cherry-picks, patches, commit notes | low to medium | yes | main instance until [#817](https://github.com/InfiniteDepo/gitdepo/issues/817) |
| Wikis and snippets, reads and edits | low to medium | yes | main instance until [#818](https://github.com/InfiniteDepo/gitdepo/issues/818) |
| New repositories, templates, forks, adoption, renames, transfers and deletion | low to medium | yes | main instance until [#819](https://github.com/InfiniteDepo/gitdepo/issues/819) |
| Mirrors, imports and exports, gc/repack, fsck, `doctor`, secret purge, backups, `dump`, snapshots and restores, moves between shares | high | yes | main instance until [#803](https://github.com/InfiniteDepo/gitdepo/issues/803) |
| Git over HTTP and SSH and the operations above for a share without a ready pod (the fallback), and opening the repository for a page or an API request (not for the file pages and file APIs, see [below](#file-pages-without-the-repository-open)) | as in the pod | yes | main instance until [#804](https://github.com/InfiniteDepo/gitdepo/issues/804) |

Reads come first: a read that fails in the pod can be run again in the main instance, so routing them needs no new consistency rule. Writes need the repository's locks to be held across the RPC and the pod to run the same hooks and checks as a push, so they come after, together with the merge path.

### The boundary

The main instances decide: who may do what, the rules, the pull requests. The Git pods do the git work, and never decide who may do what. A Git pod enforces only fixed limits that depend on nothing but the repository and the configuration, such as the size and file limits of a snippet's push.

[`build/lint-git-boundary/allowlist.txt`](../build/lint-git-boundary/allowlist.txt) lists every function of the main instances that runs git, opens a repository or asks for its path on disk, with the issue that moves it. `make lint-git-boundary` (part of `make lint-backend`, so of CI) finds the uses from the types of the code, also those through an already open repository (`ctx.Repo.GitRepo`) and the helpers of `modules/git`, and fails on a use that isn't listed, on a changed number of uses and on a line that no longer matches. So:

- New git work goes into a typed operation (below), not into the main instances. When that can't be done yet, `make lint-git-boundary-update` adds the lines, and each needs an owner: the issue whose pull request moves it (a part such as #812, not its parent #799), or `keep` with the reason why it needs no repository on disk.
- Code that moves to the pods leaves the list with the same command. What stays inside the last argument of `gitpod.RunOp` is listed apart as `[fallback]` and belongs to #804, which can turn it off; so once #798 to #803 and their parts are done, only lines of #804 and `keep` are left.

What it can't see: a method a template calls on a commit or a tree entry (the file list and the file view do), a call through an interface or a function value, the `git` program started with `os/exec` instead of `git.NewCommand`, and a path built by hand from a setting it doesn't know. The setting of #804 that turns the fallback off is the proof for those.

Two kinds of repositories have no share a pod could serve: those on the legacy share (`[repository] STORAGE_LAYOUT = legacy`, the default) and snippets (`-snippets` below the repository root). #804 has to route them or require that they move first.

### The RPC

Typed operations only (`gitpod.Op`, `POST /op` on the pod): each is one function of `modules/git` with its arguments checked on both sides (`Op.Valid`: a known name, exactly the arguments it takes, commit and blob IDs as lowercase hex only, so nothing can be read as an option or a ref; the pod only builds the one ref it needs, `refs/pull/<n>/head`). A tree's entries (`tree`) are asked for by the ID of the tree or commit, or by a commit and a path in it, with how many to skip and how many to return (at most 100,000), optionally with the entries of its folders, with folders first, or as only the paths of the files below it, which stops where it has enough. The path of a file (`file`) or of a page (`view`, where an empty path is the root) is relative, without empty, `.` or `..` segments or a NUL, at most 4096 bytes; git gets it only as a tree entry to look up and after `--` with `GIT_LITERAL_PATHSPECS`, so a file called `--output=x` or `:(glob)*` is just that file. The reader's language (`view`, to pick a README such as `README.pt-br.md`) is letters and digits in at most four parts joined by `-`, and is only compared with file names. There is no endpoint that runs a git command given by the caller. The pod opens the folder named in the request on its own share only (`repostorage.Path`), as for `/git`.

The token is the scheme of git over HTTP, with its own audience (`gitdepo-git-pod-op`), so a git token is no operation token and the other way round: signed with the share's key, naming the share, the repository folder, the operation and a hash of its arguments (the canonical encoding in the `Gitdepo-Op` header, which the pod decodes and re-encodes before it compares), valid once for a minute. As for `/git`, "once" is per pod: a token taken by one pod could be replayed, within its minute, to another replica of the share (`MIN_REPLICAS`, autoscaled, or during a rollout), where it runs the same read once more; nothing it returns goes anywhere but to the caller.

The main instance checks permissions before it calls anything: the operations are called from the same handlers and the same archive queue as before, after their permission checks, so a refused request never reaches a pod.

The main instance waits 10 seconds at most for the answer to a light operation (a file, a blob, settings paths, object IDs, lockables, a view that isn't full or detailed, a tree that isn't recursive), which comes with the first byte of output; after that it reads the repository itself, as for a pod that can't be reached. So a pod that takes connections and never answers holds no page longer than that. Archives, bundles, diffs and the full views wait as long as the request does. After such a wait the main instance reads the light operations of that share itself for 30 seconds without asking the pod (per process), so a text with 20 previews waits once and not 20 times.

### Files

A raw or media file is one `file` operation: the pod answers what the file is (blob ID, size, symbolic link, time of the last commit that changed it) and then its content. The main instance keeps what the file is in its cache (`[cache.last_commit] ITEM_TTL`), by repository, commit and path, so it can't go stale; the content is never cached. The next request for the same file is a `blob` operation, which doesn't search the history again, and a request of a client that already has the file (`If-None-Match`) needs no operation. Permissions are checked before the cache is read. These reads don't take a slot of `MAX_OPERATIONS`: a pod runs 8 of them at once for each, since they are light but last as long as their client reads. A pod that dies in the middle of a file ends the download short of its `Content-Length`, which clients report as an error.

A view never wakes a share that is scaled to zero (see [below](#wake)): the main instance reads the file from its own mount, as before.

Measured on one machine (4 cores, the pod in the same process, 2 ms of delay added to each call; whole web requests, p50/p95 in ms, the three ways taken in turn):

| File | Main instance's disk | Pod, nothing cached | Pod, details cached |
| --- | --- | --- | --- |
| README of a repository with one commit (100 requests) | 35 / 42 | 47 / 55 | 40 / 45 |
| 60,000 commits, 10,000 files: a file changed lately (100 requests) | 95 / 123 | 109 / 132 | 96 / 120 |
| The same repository: a file no commit changed since the first (40 requests) | 672 / 930 | 667 / 949 | 102 / 133 |

### Folder and file pages

The home page of a repository and every folder page is one `view` operation: the pod answers what the page shows of the path (for a folder its entries with the last commit that changed each, the last commit of the folder itself, and the files that can be its README whatever the reader's language) and then the content of the README for this reader. A path that is a file or a submodule is answered as such, so the page of a path needs one call whatever it turns out to be.

For a file the pod answers what its page shows of it (mode, size, where a symbolic link leads, the last commit that changed it, and the attributes `linguist-vendored`, `linguist-generated` and `linguist-language`/`gitlab-language`) and then its content. The page's own checks of a file (`.editorconfig`, `CODEOWNERS`, a workflow, the funding and issue template configs) read that same content, up to `[ui] MAX_DISPLAY_FILE_SIZE`, so they make no further call; an LFS pointer is followed by the main instance, from the LFS storage, as before. Markup that refers to other files or commits (file previews, commit links) still looks them up on the main instance's mount until a later part of #798, as does a file rendered in a frame (`/render/`). As before, the page looks for last commits for one second and loads the rest later (`/lastcommit/`), which is one more `view` that takes as long as it needs.

The main instance keeps a view (of a folder or a file) in its cache by repository, commit and path, once every last commit was found and if it is at most 256 KiB; it can't go stale and serves readers of every language. The content of a README or a file is never cached: a page whose view is cached asks the pod for it with a `blob` operation, and a folder without README makes no call at all. Permissions are checked before the cache is read.

Every commit and folder a reader opens is a view of its own, and anyone may open old commits of a public repository, so a view is kept for one hour only (less if `[cache.last_commit] ITEM_TTL` is shorter; reading it doesn't renew it) and holds no more than the page needs: the last commit of the folder or file whole, and of each entry's commit the committer, the date and the first line of the message. What readers can make the cache hold is therefore what they open within an hour, at most 256 KiB each; a folder of 100 entries takes about 24 KB (it was 139 KB with every commit whole). After that hour the next reader's page walks the history again, in the pod.

For a repository with at least `[cache.last_commit] COMMITS_COUNT` commits a push fills this cache for the root, as it fills the last-commit cache of a repository the main instance reads itself, so the home page of a big repository doesn't walk the history at its first view after a push. The pod doesn't have the main instance's last-commit cache. A view that looks for last commits for one second shares the slots of file reads; the later load, which takes as long as it needs, takes one of the `MAX_OPERATIONS` slots of archives and diffs, and runs in the main instance when the pod has none free.

The pod's answer is binary (names and messages exactly as git has them, also those that aren't UTF-8), behind a line with its length.

A pod that fails in the middle of an answer changes nothing for the reader: the main instance reads the view, or the rest of the README or file, from its own mount (logged as an error). A view never wakes a share that is scaled to zero.

Measured as for files above (one machine, 4 cores, the pod in the same process, 2 ms of delay added to each call; whole web requests, p50/p95 in ms, the ways taken in turn). "Nothing cached" empties the main instance's whole cache before the request, "cached" follows a full load of the last commits. Before this change the main instance's disk gave 40 / 48 and 38 / 47 for the first row and 1150 / 1348 and 311 / 341 for the second.

| Page | Main instance's disk, nothing cached | Main instance's disk, cached | Pod, nothing cached | Pod, cached |
| --- | --- | --- | --- | --- |
| Home of a repository with one commit (100 requests) | 35 / 42 | 36 / 42 | 46 / 55 | 39 / 46 |
| 60,000 commits, 10,000 files: home with 100 folders (120 requests) | 1108 / 1329 | 304 / 387 | 1108 / 1336 | 281 / 376 |
| The same repository: a folder of 100 files with a README (40 requests) | 894 / 1004 | 294 / 393 | 895 / 1053 | 286 / 353 |
| The same repository: a folder nothing changed since the first commit (20 requests) | 969 / 1139 | 273 / 392 | 977 / 1112 | 265 / 300 |

The rows without cache vary by about 100 ms at p95 from one run to the next, so the third row was measured again with 120 requests, before this change and after it in turn, twice: before, 860 / 949, 855 / 981, 808 / 875 and 810 / 913 from the main instance's disk; after, 866 / 1018 and 808 / 883 from the pod (870 / 983 and 803 / 880 from the disk), and with the view cached 278 / 339 and 272 / 294 from the pod against 287 / 329, 288 / 312, 281 / 298 and 281 / 302 before.

The rows without cache of the large repository are the one second the page looks for last commits, in the pod as in the main instance. With the view cached a page of that repository still takes about 270 ms: that is the rest of the page, not the file list (the last row makes no call to the pod).

File pages, measured the same way (100 requests each), against the previous step, where a file's page made one call to learn that the path is a file and then read the file from the main instance's mount:

| Page of a file | Before: disk, nothing cached | Before: disk, cached | Before: pod, nothing cached | Before: pod, cached | Now: disk, nothing cached | Now: disk, cached | Now: pod, nothing cached | Now: pod, cached |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| The README of a repository with one commit | 34 / 41 | 34 / 37 | 43 / 47 | 43 / 52 | 35 / 50 | 34 / 44 | 45 / 60 | 36 / 45 |
| 60,000 commits: a file changed often | 397 / 415 | 259 / 272 | 406 / 429 | 269 / 283 | 389 / 420 | 249 / 264 | 391 / 413 | 253 / 266 |
| The same repository: a file of the first commit | 939 / 1009 | 267 / 281 | 943 / 1012 | 278 / 291 | 904 / 959 | 251 / 266 | 908 / 982 | 254 / 268 |
| The same repository: a README of 5 KB, rendered | 696 / 752 | 272 / 288 | 705 / 744 | 284 / 315 | 696 / 768 | 273 / 327 | 707 / 774 | 273 / 298 |

One call per page in every pod column. Without cache the time is the search for the file's last commit, in the pod as on the main instance's disk.

Main instances and Git pods of different versions: during an upgrade a main instance can ask a pod of the version before or after its own, and the cache can hold an answer of either. The rules for every operation:

- A field is only ever added to an answer, never renamed or given another meaning; a reader ignores fields it doesn't know (gob does).
- A reader checks that an answer holds what it is about to use before it uses it, and treats an answer that doesn't as a failed pod: the main instance reads the repository itself, and doesn't keep the answer. A cached answer gets the same check. `git.DecodeView` is that check for views: a file's view without the file's details, which a pod of the version before file pages gives, is refused.
- A pod that doesn't know an operation or an argument refuses it (`Op.Valid`, answer 400). The main instance has checked the operation itself before it asked, so it takes that answer for a pod of an older version: a failed pod too, logged.
- Content after the header may be more than an older reader wants: it closes the answer.

### The contents, blob and tree APIs

`GET /contents/{path}` is one `view` operation with `detail`: the view of the path as the API shows it, which is the entry itself and, for a folder, every entry with its size, the target of a symbolic link as the link has it, the URL of a submodule and the last commit that changed it, then the content of a file. It leaves out what only a page shows (READMEs, attributes) and always looks for every last commit, so it takes a slot of `MAX_OPERATIONS` like a full view. Before, the main instance looked up each entry of a folder by itself, with a walk of the history for each; now a folder is one walk, in the pod or, without one, on the main instance. A detailed view is cached like any view, under its own key; the content never is. The answer a file change (`POST`, `PUT`, `DELETE /contents`) gives of the new file is read the same way.

`GET /git/blobs/{sha}` is one `blob` operation with `detail` (the blob's ID and size on a line, then its content, which the main instance stops reading when the blob is larger than `[api] DEFAULT_MAX_BLOB_SIZE`); a batch of blobs is one operation for each. `GET /git/trees/{sha}` is one `tree` operation, which returns the one page asked for and the number of entries; the main instance first turns a branch or tag name into an ID, which the database has ([below](#file-apis-without-the-repository-open)). Nothing of these two is cached.

The Bitbucket-compatible `browse`, `files` and `raw` requests are one `tree` operation with a path: for a folder one page of its entries (for `browse` with directories first, as Bitbucket lists them: the operation sorts, then looks up the sizes of that page only; for `files` the paths of the files below it), for anything else what the path is, followed by the content of a file, of which the main instance reads only the lines or bytes it answers. Nothing of it is cached.

| Bitbucket request (p50 / p95 in ms, 30 to 50 requests each) | Before, disk | Now, disk | Now, pod | Calls to the pod |
| --- | --- | --- | --- | --- |
| One commit: `browse` of the root | 13 / 15 | 16 / 26 | 30 / 37 | 1 |
| One commit: `browse` of the README's lines | 12 / 14 | 18 / 21 | 31 / 37 | 1 |
| One commit: `files` | 15 / 19 | 17 / 18 | 25 / 29 | 1 |
| 60,000 commits: `browse` of the root, 100 folders | 14 / 17 | 16 / 19 | 29 / 34 | 1 |
| The same repository: `browse` of a folder of 100 files | 22 / 26 | 22 / 26 | 35 / 40 | 1 |
| The same repository: `browse` of a folder of 20,000 files, the first 500 | 48 / 53 | 50 / 61 | 61 / 68 | 1 |
| The same repository: `browse` of that folder, 1,000 from the 10,000th | 76 / 82 | 80 / 90 | 92 / 110 | 1 |
| The same repository: `browse` of a file's lines | 16 / 19 | 18 / 22 | 32 / 42 | 1 |
| The same repository: `browse?type=true` of a file | 15 / 17 | 17 / 20 | 29 / 33 | 1 |
| The same repository: `files`, the first 25 of 10,000 | 14 / 16 | 18 / 20 | 26 / 31 | 1 |
| The same repository: `files`, 1,000 from the 5,000th | 20 / 24 | 23 / 28 | 30 / 33 | 1 |
| The same repository: `raw` of a file | 19 / 23 | 18 / 21 | 31 / 40 | 1 |

A pod that fails before or in the middle of an answer makes the main instance run the operation itself, so the API's answer is the same. None of them wakes a share.

The last commit of a folder's entries (`last_commit_sha`, `last_commit_when`) is found the way folder pages find it, in one walk, so the API agrees with the page. For a few entries that is another commit than the one `GET /contents/{file}` gives for the file itself, or `git log -1 -- <path>`: where a merge brought a file to its present content, the single lookup names the merge and the walk a commit on one of its sides (2 of 299 entries compared on this repository's own history).

`GET /contents` of a single file takes a slot of `MAX_OPERATIONS` too, though it does no more than a file's page: the pod only learns that the path is a file once it runs. With many clients reading files this way a pod is busy sooner, and the main instance then reads for the rest; not load tested.

Measured as the pages above (whole API requests, p50 / p95 in ms; "before" is the main instance reading each entry by itself):

| Request | Before: disk, nothing cached | Before: disk, cached | Now: disk, nothing cached | Now: disk, cached | Now: pod, nothing cached | Now: pod, cached | Calls to the pod |
| --- | --- | --- | --- | --- | --- | --- | --- |
| One commit: contents of the root (50 requests) | 28 / 34 | 25 / 29 | 19 / 21 | 19 / 24 | 29 / 33 | 17 / 19 | 1, cached 0 |
| One commit: contents of the README | 25 / 31 | 25 / 30 | 18 / 20 | 18 / 21 | 28 / 29 | 22 / 24 | 1 |
| One commit: tree, recursive | 11 / 12 | 11 / 11 | 12 / 13 | 12 / 13 | 14 / 16 | 14 / 17 | 1 |
| 60,000 commits: contents of the root, 100 folders (6 requests) | 25985 / 26765 | 24683 / 25225 | 1063 / 1077 | 274 / 275 | 1033 / 1105 | 244 / 248 | 1, cached 0 |
| The same repository: contents of a folder of 100 files (6 requests) | 31477 / 31728 | 23314 / 23486 | 843 / 897 | 264 / 267 | 871 / 907 | 241 / 248 | 1, cached 0 |
| The same repository: contents of a file changed often (30 requests) | 395 / 446 | 257 / 287 | 387 / 420 | 246 / 257 | 396 / 456 | 249 / 328 | 1 |
| The same repository: a blob by ID (50 requests) | 9 / 11 | 10 / 11 | 5 / 6 | 5 / 7 | 8 / 10 | 8 / 10 | 1 |
| The same repository: tree of the root (50 requests) | 12 / 14 | 12 / 14 | 11 / 13 | 11 / 14 | 18 / 21 | 18 / 21 | 1 |
| The same repository: tree, recursive, 10,000 files, 1,000 a page (30 requests) | 34 / 44 | 34 / 44 | 34 / 39 | 35 / 44 | 41 / 49 | 38 / 51 | 1 |

### Settings files

Some files of a repository are settings: pages read them whatever they show. Every page of a repository reads the funding file of the default branch (`FUNDING.yml` and its other names, for the sponsor button) and the pages that show code its `.editorconfig` (the tab size); the issue pages read the issue templates, the issue config and the pull request template.

They are read with one `paths` operation: it takes groups of candidate paths and answers, for each group, the first path the commit has, with its content, and after a folder the entries in it that end in one of the given extensions (the template folders). Its arguments are checked like those of every operation: a commit ID, at most 512 paths of a tree, extensions of letters and digits, a size up to which contents are sent. A page needs two groups of files, so there are two answers for a repository:

- **funding and `.editorconfig`**, one operation for both;
- **the templates**: every template folder with its files, the single-file issue and pull request templates and the issue config, one operation for all.

The main instance keeps each answer in the cache under the commit it was read from, and takes the head of the default branch from the database (the `branch` table, which every push updates), so it needs no call to know whether the answer is still the right one. A push to the default branch reads both answers right after it (as it keeps the last commits of the root of a large repository), so a page normally finds them in the cache and makes no call for them. There is one kept answer of each kind for a repository: the next one replaces it, and it stays as long as last commits do (`[cache.last_commit] ITEM_TTL`). The answer for a commit a request names (the `.editorconfig` API with `ref`) stays one hour, and an answer above 256 KiB isn't kept. Only when the cache lost them does a page make a call for each answer it needs, on top of its own: at most two more on the issue pages, one more elsewhere.

The templates an organization's `.forgejo` repository or `[repository] DEFAULT_TEMPLATES_REPO` provide are read the same way, from the share that repository is on, and only at the fixed template paths. A pull request template named in the link (`?template=`) is a file of the repository itself, read with an operation of its own and kept for an hour at most.

Permissions are unchanged and checked first: the sponsor button, the templates and the issue config are shown to everyone who may open the page they are on (an issue reader sees the templates without reading code, as before), the `.editorconfig` API needs code access. A pod that fails before or in the middle of an answer makes the main instance read the rest itself; an answer that didn't come whole from the pod isn't kept. Nothing here wakes a share. With Git pods off, or for a repository on a share that isn't routed, the main instance reads the files from its own mount on every request, as before, and keeps nothing.

One call to the pod per page is the rule. The settings files are the accepted exception: when the cache has lost their answers, a page makes one more call for them, and an issue page two more; the 50 ms target holds all the same.

The head of the default branch comes from the database only for a routed share. If the `branch` table is behind the repository (a change made on disk behind gitdepo's back), the settings shown are those of the commit the table names until the next push or branch sync.

Measured as the pages above (whole requests, p50 / p95 in ms, 30 to 60 requests each, 2 ms added to each call to the pod; both repositories have a funding file, an `.editorconfig`, three issue templates, an issue config and a pull request template). "Before" reads the settings files from the main instance's mount. "Empty cache" is the worst case: nothing kept, so the page's own read and the settings are all read by the pod. "After a push" is the usual case: the settings were kept by the push and only the page's own read is new. The calls are all calls to the pod for the page.

| Request | Before, disk | Now, disk | Now, pod, empty cache | Calls | Now, pod, after a push | Calls |
| --- | --- | --- | --- | --- | --- | --- |
| One commit: home page (sponsor button) | 53 / 68 | 48 / 64 | 79 / 97 | 2 | 58 / 76 | 1 |
| One commit: a file's page (tab size) | 53 / 60 | 50 / 57 | 80 / 94 | 2 | 60 / 71 | 1 |
| One commit: issue list | 48 / 53 | 45 / 62 | 75 / 102 | 2 | 36 / 82 | 0 |
| One commit: new issue, choose a template | 49 / 63 | 40 / 49 | 68 / 79 | 2 | 30 / 35 | 0 |
| One commit: new issue from a template | 56 / 71 | 41 / 49 | 69 / 79 | 2 | 32 / 36 | 0 |
| One commit: API `issue_templates` | 17 / 20 | 20 / 24 | 23 / 32 | 1 | 3 / 3 | 0 |
| One commit: API `editorconfig` | 14 / 16 | 18 / 22 | 31 / 36 | 1 | 15 / 17 | 0 |
| 60,000 commits: home page | 1391 / 1425 | 1376 / 1398 | 1415 / 1430 | 2 | 1394 / 1413 | 1 |
| The same repository: a file's page | 534 / 602 | 534 / 593 | 559 / 587 | 2 | 543 / 573 | 1 |
| The same repository: issue list | 343 / 372 | 335 / 369 | 361 / 409 | 2 | 325 / 356 | 0 |
| The same repository: new issue, choose a template | 341 / 385 | 328 / 351 | 359 / 401 | 2 | 321 / 334 | 0 |
| The same repository: new issue from a template | 349 / 368 | 325 / 338 | 355 / 366 | 2 | 320 / 330 | 0 |
| The same repository: API `issue_templates` | 17 / 21 | 17 / 19 | 20 / 21 | 1 | 2 / 3 | 0 |
| The same repository: API `editorconfig` | 14 / 16 | 17 / 20 | 29 / 36 | 1 | 14 / 15 | 0 |

With an empty cache a page is up to 49 ms slower at p95 than before (the issue list of the small repository, two calls), after a push it is as fast as before or faster, because the main instance no longer reads the files itself. With Git pods off the `editorconfig` API is 3 to 4 ms slower, as the read goes through the operation's encoding in the main instance; the pages are not slower.

### Rendered files, file lists, previews and profile READMEs

These reads use the operations above, and none of them needs the repository open on the main instance:

- **Profile READMEs** (a user's or an organization's `.profile` repository): a light `view` of the root of the default branch, whose head comes from the `branch` table for a routed share, as for the settings files. A light view has the entries and the READMEs of a folder and no last commit of any entry, so reading it takes the same time whatever the length of the history (a profile whose README a bot changes every hour has a long one). It picks the README as a repository's home does (the reader's language first) and sends its content in the same answer; the view is kept in the cache under its commit, so the next request only asks for the README's content, and the pages that only show the profile's tabs ask nothing more.
- **A file rendered on its own** (`/render/`, the frame a rendered file is shown in) and **the code of a link to lines of a file** (the "Show code" button after such a link in a comment or another rendered text, see below): the `file` operation in its preview form, which answers with the language the repository's attributes give the file and doesn't search the history for the file's last change, which neither shows. A file of up to 32 KiB is kept in the cache with its content for an hour at most, under the repository, the commit and the path; a link with an abbreviated commit ID is read by the pod too, but not kept, since an abbreviation can come to name another commit or none. That a commit has no such file is kept for a minute, so a dead link doesn't ask the pod on every click.
- **The file list of "find a file"** (`/tree-list/`): the `tree` operation, 100,000 entries per call.

**"Show code".** A link to lines of a file of this instance (`…/src/commit/<id>/<path>#L2-L5`) used to be replaced by a box with those lines when the text was rendered, one read for each link. Now rendering reads nothing for it, neither the repository nor a pod nor the cache: the link stays a link and gets a "Show code" button, the same whether the file exists or the reader may see it. A click asks the main instance (`GET /-/file-preview`) for the box of that one link; a second click hides it again without another request. The endpoint looks the linked repository up and checks on every request that the reader may read its code, before the cache or the pod; no access, no such repository, no such file and no such lines give the same empty "not found" answer, which the page shows as a short text. There is no button where no script runs (mail, feeds, API output) or with `[markup] FILEPREVIEW_MAX_LINES = 0`; the setting is still the most lines a box shows (50 by default).

Permissions are unchanged and checked first. A pod that fails before or in the middle of an answer makes the main instance read the file itself, and none of these reads wakes a sleeping share.

**Calls per page.** A profile page, a rendered file and a file list make one call each. A text with links to lines of files makes none, however many it has; a click on "Show code" makes one, and none when the file is in the cache.

Measured as the pages above (whole requests, p50 / p95 in ms, 30 to 60 requests each, 2 ms added to each call to the pod). "Before" reads from the main instance's mount. "Empty cache" includes the page's call for the settings files where the page is one of a repository.

| Request | Before, disk | Now, disk | Now, pod, empty cache | Calls | Now, pod, settings files kept | Calls | Now, pod, cached | Calls |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Profile page: a README of 5 KB that each of 30,000 commits changed | 15 / 25 | 15 / 27 | 27 / 31 | 2 | 27 / 31 | 2 | 14 / 20 | 1 |
| The same profile: the repositories tab | 13 / 13 | 13 / 21 | 26 / 32 | 2 | 26 / 35 | 2 | 6 / 9 | 0 |
| One commit: a file rendered on its own | 20 / 24 | 22 / 25 | 40 / 45 | 2 | 28 / 34 | 1 | 17 / 20 | 0 |
| 60,000 commits: a README of 5 KB rendered on its own | 217 / 228 | 217 / 231 | 237 / 252 | 2 | 225 / 238 | 1 | 211 / 221 | 0 |
| One commit: the file list | 24 / 33 | 22 / 27 | 39 / 53 | 2 | 28 / 32 | 1 | 28 / 35 | 1 |
| 60,000 commits: the file list, 30,100 files | 789 / 894 | 421 / 514 | 440 / 538 | 2 | 425 / 519 | 1 | 427 / 533 | 1 |
| One commit: a text with a link to lines of a file | 39 / 50 | 23 / 30 | 31 / 37 | 1 | 15 / 17 | 0 | 16 / 29 | 0 |
| 60,000 commits: a text with a link to lines of a file | 43 / 49 | 24 / 29 | 31 / 36 | 1 | 15 / 22 | 0 | 15 / 24 | 0 |
| The same repository: a text with 20 such links to different files | 379 / 418 | 40 / 52 | 46 / 54 | 1 | 28 / 34 | 0 | 29 / 41 | 0 |
| One commit: a click on "Show code" | – | 18 / 20 | 22 / 36 | 1 | 21 / 26 | 1 | 4 / 6 | 0 |
| 60,000 commits: a click on "Show code" | – | 21 / 25 | 26 / 31 | 1 | 25 / 31 | 1 | 4 / 5 | 0 |

The largest rise at p95 is 24 ms (a large file rendered on its own, with an empty cache and two calls; the rendered files were measured with 150 requests each). With Git pods off the profile page takes what it took before, whatever the length of the profile repository's history; the file list is faster than before, since it no longer builds an object for each entry. The rows of the links and the click were measured in a later run, "before" being the boxes rendered with the text (which through a pod took 455 / 510 ms and 21 calls for the text with 20 links). The profile repository of the run got its files without a push, so its settings files were never kept: its second call is theirs.

### Commit links and the LFS locks page

**Commit links.** A word of 7 to 64 hex digits in a rendered text becomes a link to the commit when the repository has such an object. The renderer no longer opens the repository for that: it asks `files_service.ObjectsExist`, which for a routed share sends the words to the pod in one `objects` operation (at most 256 IDs, each 7 to 64 lowercase hex digits, answered with one byte each) and otherwise looks itself, with one git process for all of them (a word the repository lacks is an answer, not a failure that ends the process: each used to start a new one).

- Only words that can become a link are asked for: nothing inside code blocks, inline code or links, which are never linked. A log pasted into a code block costs nothing.
- A page asks once for all its texts before it renders them: an issue or pull request page for the title, the description, every comment and the commits its pushes list; the review comments of "Files changed"; the commit lists (commits, a pull request's commits, compare, the commit graph, the branch list) and a folder's last commits for their messages; the release notes of the releases page and of a feed; the descriptions of the milestones and projects lists; the titles of the Actions runs list. A page with texts of several repositories (the dashboard's feed and milestones) asks once for each repository. Only texts that are rendered are read for that, never stored data such as the commit IDs of a push in a feed entry or a push comment: a feed or a pull request whose texts name no commit asks nothing and opens no repository. Rendering then reads the answers kept for the request.
- A text rendered on its own (a preview while writing, a page without the step above) asks once, with all its words.
- A request looks up 1,024 different words of a repository at most, with pods on or off (4 operations of 256 with a pod); words past those get no link in that request. Full IDs (40 or 64 digits) go first, then words with a letter, then plain numbers, over all texts of the question, and one question looks up 128 plain numbers at most, so a long list of numbers neither takes the place of a commit ID nor costs much.
- The answers are kept in the cache per repository and word: 10 minutes for a word the repository has, one minute for one it lacks. So a commit pushed a moment ago gets its link within a minute, and a link to a commit that a secret purge or a gc removed stays for 10 minutes at most and leads to "not found". A word never says more than the text it stands in: as before, whoever may read the text gets its links.

**The LFS locks page** (repository settings) marks each lock whose path is a file of the default branch, and whether the `lockable` attribute is set for it. It used to clone the repository into a temporary folder for that; now one `lockables` operation answers both for all locks of the page from the commit itself (at most 512 paths; the page shows fewer), and the head of the default branch comes from the `branch` table for a routed share. Nothing is cached: the page is for administrators and rare.

Both need the right to see the page first, neither wakes a sleeping share, and a pod that fails before or in the middle of its answer makes the main instance look itself.

Measured as the pages above (whole requests, p50 / p95 in ms, 40 to 60 requests each, 2 ms added to each call to the pod). "Empty cache" includes the page's calls for the settings files.

| Request | Before, disk | Now, disk | Now, pod, empty cache | Calls | Now, pod, settings files kept | Calls | Now, pod, cached | Calls |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| One commit: an issue with 50 comments that each name two commits and two words that are none | 416 / 460 | 350 / 367 | 369 / 391 | 3 | 341 / 355 | 1 | 50 / 60 | 0 |
| 60,000 commits: the same issue | 607 / 757 | 537 / 561 | 559 / 571 | 3 | 536 / 557 | 1 | 240 / 254 | 0 |
| One commit: a text with a commit ID | 18 / 27 | 17 / 19 | 25 / 27 | 2 | 14 / 16 | 1 | 9 / 9 | 0 |
| 60,000 commits: a text with a commit ID | 17 / 19 | 17 / 19 | 26 / 27 | 2 | 15 / 16 | 1 | 9 / 10 | 0 |
| One commit: the commit list | 26 / 32 | 25 / 27 | 34 / 36 | 1 | 23 / 25 | 0 | 23 / 24 | 0 |
| 60,000 commits: the commit list (no message names a commit) | 430 / 446 | 421 / 441 | 427 / 443 | 1 | 416 / 427 | 0 | 417 / 485 | 0 |
| One commit: the LFS locks page, 20 locks | 36 / 47 | 33 / 42 | 41 / 54 | 2 | 30 / 32 | 1 | 30 / 36 | 1 |
| 60,000 commits: the LFS locks page, 20 locks | 258 / 265 | 227 / 240 | 236 / 259 | 2 | 225 / 234 | 1 | 226 / 233 | 1 |

A pasted log, measured the same way in the repository with 60,000 commits, with pods off (p50 / p95 in ms): a text with one commit ID takes 30 / 44; with 200, 1,200 and 10,000 numbers in a code block before the ID it takes 28 / 32, 30 / 34 and 38 / 54 (with 200 it took 1,006 / 1,096 while every word was looked up by a git process of its own); with 10,000 numbers outside code it takes 258 / 272, against 235 / 258 for the same text without a number that can be an ID.

The largest rise at p95 with a pod is 8 ms (a text with one commit ID in the large repository, empty cache, two calls); the issue page is faster in every column, since its 51 texts no longer each open the repository. Most of what is left of the issue page with an empty cache is git looking for the about 120 different words, of which 100 are no objects (about 2 ms each: a word git doesn't find makes it look at the pack folder again); that time is the pod's now.

### File pages without the repository open

Every page of a repository used to start by opening the repository on the main instance (`RepoAssignment`), whoever read its files afterwards. For a repository on a routed share, a `GET` or `HEAD` of the pages a Git pod reads no longer does: the home page and the paths under `/src/`, `/raw/`, `/media/`, `/render/`, `/tree-list/` and `/lastcommit/` (`isGitPodPage`, `ctx.Repo.NoGitRepo`). Every other request, a request for an empty repository, and every request with Git pods off or for a share that isn't routed, opens the repository as before.

**The commit of the page** comes from the database:

- the default branch and a `/branch/` path from the `branch` table, which a push updates before it ends;
- a `/tag/` path from the `release` table (the tag's exact name, not a draft);
- a `/commit/` path with a full ID is that ID; if no commit has it, the page's read says so and the answer is the 404 it was.

What the database doesn't know is found in the repository, which the main instance then opens as before, so the answer is the same, a 404 included: an abbreviated commit ID, `HEAD`, a renamed branch, a legacy URL without the kind of ref, a tag the database has no row for, a name that isn't there. Two things can differ for a moment: the database learns of a pushed tag just after the push, so a tag that was moved can still show its earlier commit, and a branch changed on disk behind gitdepo's back shows the commit of its row until the next push or sync.

**What else these pages took from the open repository:**

- The number of commits on the home page. A push counts it and the cache keeps it (`[cache] ITEM_TTL`), as before, so a page usually has it. A page that finds none asks the pod to count with the root's view (`count` of the `view` operation, `View.Commits`), still in one call, and keeps the number. A view kept without the number is read again then. When the main instance reads the view itself, it counts as before.
- A file by its blob ID (`/raw/blob/<id>`, `/media/blob/<id>`): one `blob` operation with the size first (`files_service.OpenBlob`), for every repository.
- The commit in the request's context has only its ID. A reader that needs more opens the repository with `ctx.Repo.OpenGitRepo`: the feed of a branch or a file does (history is #812).
- The check that the `branch` table still matches the repository (owners and admins, on the home page) is skipped: the page took its commit from that table.

A page that runs this way doesn't notice that a repository is missing on disk ("broken"); its read fails instead.

With no ready pod, a pod that fails or one that sleeps, each reader opens the repository for its own read, so the page is the same and no share is woken.

Whole requests, p50 / p95 in ms, before → after, with 2 ms added to each call to the pod, in a repository with one commit and in one with 60,000 commits, with the cache keeping the number of commits as an installation's does (`[cache] ITEM_TTL`). "Settings kept" is the state after a push that didn't change the settings files: only the page's own read is new.

| Page | Pods off, empty cache | Pods off, warm | Pod, empty cache | Calls | Pod, settings kept | Calls | Pod, warm | Calls |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| One commit: home | 38 / 51 → 39 / 44 | 36 / 42 → 36 / 44 | 63 / 69 → 50 / 59 | 2 | 49 / 62 → 35 / 46 | 1 | 33 / 40 → 19 / 21 | 1 |
| 60,000 commits: home (100 folders) | 1359 / 1386 → 1356 / 1378 | 78 / 94 → 82 / 92 | 1393 / 1408 → 1378 / 1391 | 2 | 1375 / 1415 → 1360 / 1377 | 1 | 40 / 47 → 26 / 30 | 1 |
| 60,000 commits: folder of 100 files | 1075 / 1149 → 1084 / 1122 | 63 / 79 → 66 / 76 | 1106 / 1127 → 813 / 853 | 2 | 1088 / 1126 → 797 / 825 | 1 | 49 / 60 → 33 / 42 | 1 |
| One commit: file | 41 / 45 → 40 / 44 | 38 / 48 → 37 / 43 | 64 / 77 → 44 / 47 | 2 | 49 / 55 → 30 / 38 | 1 | 36 / 46 → 19 / 21 | 1 |
| 60,000 commits: file changed often | 501 / 514 → 495 / 516 | 34 / 37 → 34 / 38 | 525 / 545 → 226 / 235 | 2 | 512 / 530 → 212 / 220 | 1 | 35 / 39 → 19 / 27 | 1 |
| 60,000 commits: the same file by commit ID | 503 / 532 → 491 / 507 | 31 / 35 → 30 / 33 | 531 / 560 → 225 / 236 | 2 | 518 / 539 → 212 / 220 | 1 | 32 / 41 → 19 / 20 | 1 |
| One commit: raw file | 27 / 29 → 28 / 30 | 25 / 26 → 26 / 29 | 49 / 51 → 33 / 35 | 2 | 34 / 41 → 18 / 20 | 1 | 25 / 27 → 11 / 21 | 1 |
| 60,000 commits: raw file | 483 / 498 → 487 / 497 | 205 / 214 → 206 / 214 | 508 / 523 → 215 / 221 | 2 | 492 / 508 → 200 / 207 | 1 | 26 / 28 → 11 / 12 | 1 |
| 60,000 commits: raw blob by ID | 298 / 310 → 300 / 312 | 20 / 23 → 21 / 24 | 310 / 317 → 26 / 29 | 1 → 2 | 293 / 306 → 11 / 12 | 0 → 1 | 17 / 19 → 11 / 12 | 0 → 1 |
| 60,000 commits: find-file list (30,100 files) | 616 / 637 → 628 / 636 | 344 / 353 → 346 / 362 | 642 / 657 → 342 / 358 | 2 | 622 / 642 → 337 / 347 | 1 | 352 / 367 → 332 / 353 | 1 |

No page is slower, with pods or without. With a warm pod a page saves what opening the repository took, 6 to 16 ms. With an empty cache a file, raw file or file list no longer waits about 300 ms for the main instance to count the commits of the page's commit, which only the home page shows; the home page's count moved into the pod's one call. The second call with an empty cache is the page's call for the settings files, as before. A blob by its ID was read by the main instance before and is one call now.

### Blame

The blame page of a file and the blame API are one `blame` operation each (`files_service.Blame`, `git.Repository.GetBlame`): its arguments are a commit ID, the path, whether to leave out `.git-blame-ignore-revs`, the size from which a file isn't blamed (`[ui] MAX_DISPLAY_FILE_SIZE`, sent with the request so a file that is too large is never blamed) and, for the API, the range of lines. The pod answers what the path is (mode and size), the output of `git blame --porcelain`, whether `.git-blame-ignore-revs` was used or made git fail (then the pod blames again without it and says so), and for the page the file's language attribute and each commit it names, once, as git stores it; for the API the number of lines of the file. The answer is binary (names and messages as git has them, also those that aren't UTF-8) behind a line with its length, so an answer that was cut off is noticed and the main instance blames the file itself. The main instance finds the commit of a branch or tag, checks permissions first, and keeps the users and avatars, the highlighting and the HTML. Nothing is cached. A page never wakes a sleeping share; without a ready pod, or with Git pods off, the main instance runs the same function.

Measured as the pages above (one machine, the pod in the same process, 2 ms added to each call; whole requests, p50 / p95 in ms, two runs each; the settings files kept). "Before" blamed on the main instance, also with a pod.

| Request | Before: pods off | Before: warm pod | Now: pods off | Now: warm pod | Calls to the pod |
| --- | --- | --- | --- | --- | --- |
| A README of one commit: page (100 requests) | 7 / 8, 7 / 8 | 7 / 8, 7 / 7 | 7 / 8, 7 / 10 | 12 / 12, 12 / 16 | 0 → 1 |
| 3,000 lines, 1,500 commits: page (60 requests) | 386 / 455, 384 / 397 | 384 / 435, 383 / 395 | 379 / 388, 383 / 405 | 385 / 399, 388 / 402 | 0 → 1 |
| A README of one commit: API (100 requests) | 4 / 14, 4 / 5 | 4 / 10, 4 / 5 | 5 / 5, 4 / 5 | 9 / 10, 9 / 10 | 0 → 1 |
| 3,000 lines, 1,500 commits: API, lines 1 to 1,000 (60 requests) | 213 / 267, 208 / 219 | 212 / 276, 209 / 224 | 209 / 265, 208 / 267 | 215 / 311, 216 / 266 | 0 → 1 |

With a warm pod a blame takes 5 to 8 ms more at p50 (the 2 ms delay, the token and the encoding), and at most 42 ms more at p95 against the same run before (the API of the large file, whose p95 varies by about 50 ms from run to run, with pods off too). With Git pods off the times are those of before, and the page and the API answer the same as before.

### Commit lists

The commits page (`/commits/branch/…`, `/commits/tag/…`, `/commits/commit/…`), the history of a file, the search in commits and `GET /repos/{owner}/{repo}/commits` are one `commits` operation each (`files_service.CommitList`, `git.Repository.GetCommitList`). Its arguments are a commit ID and either a page (how many commits to skip and to list, at most 1,000; a commit ID whose history is left out, the API's `not`; a path; whether to follow the file across renames) or the text of a search (at most 1,024 bytes, and whether to search all branches); and what to answer with the commits: the number of commits of the listed history, the number of commits of the whole history (for the count every commits page shows, when the cache doesn't have it; the main instance then keeps it as it keeps the one of a push), the renames of the oldest listed commit (where the page links the file's earlier history), the lines added and removed and the files changed by each commit (the API's `stat` and `files`), and which words of the commit messages are objects of the repository (the page's commit links, so rendering them asks the pod nothing more). The path is a pathspec as it always was (`*.txt` lists the commits of every such file); one with pathspec magic (`:(glob)…`) is not an argument of the operation, and the main instance lists those itself, as it does a page of more than 1,000 commits. The pod answers the commit IDs in order and each commit once, as git stores it, in a binary answer behind a line with its length: an answer that was cut off is noticed and the main instance lists the commits itself.

The main instance checks permissions first and finds the commit of a branch or tag in the database, so these pages and the API request run without the repository open ([as the file pages](#file-pages-without-the-repository-open)): the repository is opened only for a ref the database doesn't know (a short commit ID, a ref that is neither a branch nor a tag, the old link form `/commits/<ref>`), and such a request then still lists through the pod once the commit is found. Users and avatars, signature checks, commit statuses, tags and the HTML stay in the main instance. A signature check of a commit that came without its repository (these lists, and the last commit of the file pages) takes the default signing key from the instance's own git config (`git.InstanceDefaultPublicGPGKey`, read at most once a minute), which is where `[repository.signing] SIGNING_KEY = default` has it; a `commit.gpgsign` or `user.signingkey` someone wrote into one repository's own config on disk, which gitdepo never does, is not read for them. Nothing but the number of commits is cached. A list never wakes a sleeping share; without a ready pod, with a pod that fails midway, or with Git pods off, the main instance runs the same function and answers the same.

Measured as the pages above (one machine, the pod in the same process, 2 ms added to each call; whole requests, p50 / p95 in ms; "cached" has the number of commits and the settings files kept, "nothing cached" neither, so the page then also reads its settings files with a second call, as every page does). "Before" listed on the main instance, also with a pod.

| Request | Before: pods off, nothing cached | Before: pods off, cached | Before: pod, cached | Now: pods off, nothing cached | Now: pods off, cached | Now: pod, nothing cached | Now: pod, cached | Calls to the pod |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| One commit: commits page (60 requests) | 43 / 52 | 40 / 50 | 36 / 42 | 32 / 35 | 30 / 32 | 39 / 42 | 23 / 34 | 0 → 1 |
| 60,000 commits: commits page (40 requests) | 326 / 380 | 60 / 76 | 56 / 71 | 291 / 304 | 44 / 55 | 299 / 305 | 38 / 52 | 0 → 1 |
| The same repository: page 500 of the commits | 424 / 514 | 165 / 190 | 162 / 180 | 386 / 404 | 143 / 155 | 393 / 411 | 136 / 173 | 0 → 1 |
| The same repository: commits page of a commit ID | 316 / 480 | 54 / 67 | 52 / 65 | 288 / 297 | 41 / 47 | 299 / 312 | 37 / 47 | 0 → 1 |
| One commit: history of the README (60 requests) | 49 / 57 | 46 / 52 | 41 / 49 | 37 / 47 | 34 / 37 | 44 / 47 | 27 / 29 | 0 → 1 |
| 60,000 commits: history of a file changed often (20 requests) | 1334 / 1649 | 1062 / 1163 | 1049 / 1100 | 1225 / 1251 | 979 / 1040 | 1230 / 1364 | 967 / 1006 | 0 → 1 |
| The same repository: history of a file of the first commit (10 requests) | 1863 / 1917 | 1611 / 1672 | 1608 / 1981 | 1875 / 2124 | 1618 / 2162 | 1888 / 2333 | 1620 / 1712 | 0 → 1 |
| The same repository: search in commits (10 requests) | 547 / 561 | 307 / 333 | 305 / 348 | 587 / 626 | 332 / 347 | 608 / 752 | 332 / 339 | 0 → 1 |

The API caches nothing, so its columns are pods off and a warm pod, three runs each (the machine varied by 10 to 20% between runs, with pods off too):

| API request | Before: pods off | Before: warm pod | Now: pods off | Now: warm pod | Calls to the pod |
| --- | --- | --- | --- | --- | --- |
| One commit: `GET /commits` (60 requests) | 25 / 29, 31 / 40, 27 / 30 | 25 / 27, 31 / 37, 27 / 32 | 31 / 34, 31 / 36, 36 / 45 | 31 / 40, 31 / 35, 36 / 41 | 0 → 1 |
| 60,000 commits: 30 commits with their lines and files (30 requests) | 405 / 447, 488 / 651, 449 / 493 | 407 / 443, 503 / 654, 448 / 477 | 450 / 611, 493 / 622, 502 / 622 | 451 / 576, 493 / 661, 500 / 674 | 0 → 1 |
| The same repository: 30 commits without them (40 requests) | 260 / 269, 293 / 443, 284 / 345 | 260 / 269, 293 / 425, 285 / 347 | 285 / 310, 302 / 471, 344 / 465 | 284 / 316, 300 / 386, 358 / 496 | 0 → 1 |
| The same repository: commits of a file changed often (20 requests) | 910 / 1133, 1195 / 1520, 1007 / 1242 | 904 / 955, 1178 / 1742, 1007 / 1377 | 1037 / 1492, 1019 / 1382, 1097 / 1429 | 1054 / 1578, 1023 / 1538, 1129 / 1549 | 0 → 1 |
| The same repository: commits of a file, followed (20 requests) | 517 / 531, 604 / 890, 562 / 701 | 514 / 540, 581 / 849, 560 / 638 | 574 / 882, 543 / 856, 568 / 791 | 572 / 614, 554 / 961, 559 / 859 | 0 → 1 |

With a warm pod a list takes as long as with pods off in the same run (within a few ms at p50; the p95 of the large repository's API requests varies by 100 ms and more from run to run, with pods off and before too). The pages are a few ms faster than before, since the commits a message names are looked up with the list; the API request of a small repository takes about 5 ms more than before, with pods off too, for the two git processes that now list the IDs and read the commits where one `git log` did both.

### File APIs without the repository open

The API routes that read files did the same: a middleware (`ReferencesGitRepo`) or the handler opened the repository to find the commit of the `ref`, and the pod then read. For a repository on a routed share a `GET` or `HEAD` of these routes runs without it (`context.ReadsGitRepo`, or no middleware at all): `/raw/`, `/media/`, `/editorconfig/`, `/contents`, `/git/trees/{sha}`, `/git/blobs`, `/file-contents` and the ref of `/archive/`, `/zipball/`, `/tarball/` and `/bundle/`. The MCP tools that list and read files (`git_tree_list`, `git_file_read`) call `/contents` and `/raw/`, so they follow. With Git pods off, for a share that isn't routed and for an empty repository, every one of them opens the repository as before.

**The commit** comes from the database, by `git_model.RefCommitID`, which reads a name as git does: a full commit ID is itself, else a tag (`release` table), else a branch (`branch` table); no `ref` is the default branch. The legacy form of `/raw/` and `/media/` without `ref`, where the path may start with a ref, is read by `git_model.RefCommitIDInPath` in the order the repository was asked in: a branch, a tag, `HEAD`, else a path in the default branch.

What the database doesn't know is found in the repository, which the main instance opens for that lookup as before (these lookups are #812):

- an abbreviated ID, `HEAD` as a `ref`, a full ref name (`refs/heads/main`), an expression (`main~1`), a name that isn't there;
- a commit ID where the answer depends on the lookup itself: the ref of `/file-contents` (its answer names the commit, and the ID may be an annotated tag's), a legacy `/raw/` or `/media/` path whose first part is as long as a commit ID, in capitals too (its 404 names the commit), and an archive by a commit ID (a commit must exist before a build is queued).

The two moments of the pages apply: a tag just pushed or moved, and a branch changed on disk behind gitdepo's back. For a `/raw/` path without `ref` that starts with the name of a tag the database doesn't have yet, that means the path is read in the default branch.

**A full commit ID as the `ref`** of the other routes is not looked up: the read is the first to tell that no commit has it, or that it is the ID of a tree or a blob, and its "not found" is the answer the lookup gave (404; 400 for `/git/trees/`; `/editorconfig/` without a text). An annotated tag's ID is read as its commit, as before. Only `/contents` tells a missing commit from a missing path in its 404: there a path that isn't found in a commit given by its full ID costs one more operation, the light view of the commit's root (kept like any view, so once per commit). The file list of a page (`/tree-list/commit/<id>`) answers 404 for the ID of a tree, which the `tree` operation would list (`TreeList.OfTree`).

`/file-contents` reads each distinct path with one `view` operation with `detail`, as `/contents` does, under its one deadline, and no longer opens a repository of its own beside the one of the request; its folder entries come from that view. The handlers behind `ReadsGitRepo` find `ctx.Repo().GitRepo` nil and pass it on: every reader of `services/repository/files` opens the repository for its own read when no pod answers, so the answer is the same and no share is woken. `/git/trees/<name of an annotated tag>` gives the commit's ID as `sha` here and the tag object's ID where the repository is open, and so does the `Link` header of an archive of such a tag. An archive of an annotated tag is found by the tag's commit here and by the tag object's ID where the repository is open (the web download), so the first download of each kind builds it; the files are the same.

Whole API requests, p50 / p95 in ms, before → after, measured as the pages above (2 ms added to each call to the pod, the cache kept as an installation's; "settings kept" is the state after a push):

| Request | Pods off, empty cache | Pods off, warm | Pod, empty cache | Calls | Pod, settings kept | Calls | Pod, warm | Calls |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| One commit: raw file | 30 / 40 → 33 / 41 | 30 / 38 → 33 / 58 | 42 / 50 → 22 / 33 | 1 | 42 / 52 → 22 / 29 | 1 | 34 / 39 → 13 / 21 | 1 |
| 60,000 commits: raw file | 238 / 265 → 244 / 290 | 240 / 284 → 245 / 260 | 252 / 304 → 222 / 236 | 1 | 252 / 269 → 223 / 243 | 1 | 46 / 59 → 13 / 15 | 1 |
| 60,000 commits: raw file of a branch (ref=main) | 217 / 248 → 211 / 225 | 218 / 243 → 211 / 225 | 231 / 254 → 214 / 228 | 1 | 232 / 243 → 214 / 224 | 1 | 24 / 28 → 12 / 15 | 1 |
| 60,000 commits: raw file by commit ID | 217 / 292 → 212 / 263 | 218 / 229 → 211 / 220 | 232 / 276 → 215 / 227 | 1 | 233 / 333 → 214 / 228 | 1 | 25 / 35 → 12 / 14 | 1 |
| 60,000 commits: editorconfig | 22 / 27 → 20 / 25 | 22 / 25 → 20 / 24 | 37 / 41 → 20 / 25 | 1 | 18 / 20 → 3 / 4 | 0 | 18 / 21 → 3 / 4 | 0 |
| One commit: contents of the README | 31 / 37 → 27 / 32 | 27 / 32 → 25 / 33 | 46 / 57 → 20 / 23 | 1 | 46 / 52 → 20 / 22 | 1 | 33 / 37 → 11 / 13 | 1 |
| 60,000 commits: contents of a file changed often | 538 / 655 → 512 / 532 | 28 / 31 → 24 / 28 | 564 / 751 → 214 / 224 | 1 | 553 / 706 → 214 / 226 | 1 | 34 / 48 → 11 / 13 | 1 |
| 60,000 commits: contents of that file by commit ID | 533 / 578 → 521 / 539 | 32 / 40 → 31 / 39 | 548 / 583 → 214 / 227 | 1 | 548 / 657 → 214 / 229 | 1 | 33 / 38 → 11 / 13 | 1 |
| 60,000 commits: contents of a folder of 100 files | 1188 / 1262 → 1106 / 1178 | 54 / 64 → 53 / 56 | 1242 / 1291 → 822 / 874 | 1 | 1197 / 1220 → 830 / 855 | 1 | 23 / 25 → 3 / 4 | 0 |
| 60,000 commits: blob by ID | 7 / 9 → 8 / 10 | 7 / 9 → 8 / 11 | 10 / 14 → 11 / 13 | 1 | 11 / 12 → 11 / 14 | 1 | 11 / 12 → 11 / 14 | 1 |
| 60,000 commits: tree of the root of a branch | 15 / 21 → 18 / 21 | 16 / 18 → 18 / 29 | 23 / 27 → 21 / 24 | 1 | 23 / 27 → 22 / 26 | 1 | 23 / 27 → 22 / 33 | 1 |
| 60,000 commits: tree, recursive (10,000 files, 1,000 a page) | 77 / 108 → 74 / 103 | 79 / 93 → 77 / 91 | 83 / 94 → 73 / 85 | 1 | 81 / 97 → 73 / 104 | 1 | 80 / 103 → 73 / 94 | 1 |
| 60,000 commits: three files at once | 1059 / 1213 → 1087 / 1161 | 66 / 75 → 73 / 87 | 1107 / 1153 → 772 / 825 | 3 | 1100 / 1153 → 768 / 860 | 3 | 82 / 94 → 31 / 39 | 3 |
| 60,000 commits: archive of a branch, built before | 14 / 25 → 14 / 22 | 14 / 30 → 14 / 30 | 15 / 29 → 9 / 24 | 0 | 15 / 32 → 9 / 21 | 0 | 15 / 28 → 10 / 20 | 0 |

No request is slower: with pods off the numbers are the same (a few ms either way between runs), and through a pod every request saves what opening the repository and looking up the ref took, 10 to 25 ms on a warm cache, with the same number of calls. With an empty cache, a file's contents and a folder's contents no longer wait about 300 ms for the ref lookup's count of commits on the main instance. Three files at once are three calls, as before.

### Checks of a push

The checks of a push need the pushed commits, which are in the quarantine of `receive-pack`, next to the hook: in the Git pod. With `[git_pods] PUSH_FACTS = true` the main instance decides without reading them itself:

1. The hook sends the updated refs, as always. The main instance looks up the rules and answers with the facts it needs (`git.PushFact`), or decides at once if no rule looks into the commits (one call, as before).
2. The hook asks git for these facts and sends the output, unread, with a second call. The kinds are fixed: whether the update drops commits, the raw new commits (for their signatures), the changed paths, the ID, author email and message of the new commits, and their files with sizes. There is no way to ask for another git command.
3. The main instance works out again what it needs, checks it against what came and decides. It never asks a third time.

The push is refused if a fact is missing, is about other commits than the push, starts at another commit or lacks the size of a file, or if git failed in the hook. All facts of a call together are at most 32 MiB, in the hook as in the main instance; a push above that is refused with a message to push in smaller batches, and the limits of a push rule (1000 new commits, 16 MiB of messages) stay. Without the setting, or for a hook of an older version, the main instance reads its own mount as before. The setting also applies to hooks that run in the main instances.

What a Git pod is trusted with: the facts are what git says in the pod, so whoever controls a pod can lie about a push to its own share. That gives them nothing new: the same pod has the share's repositories mounted for writing and runs `receive-pack` itself, so it could already skip the hook or write a branch directly, and the relay token reaches no repository of another share. What a pod can't do is decide for the main instance: who pushes and what they may do, which rules apply and whether a signature belongs to a verified key are read from the database, and signatures are checked there on the raw commits. The key the server itself signs with (`[repository.signing] SIGNING_KEY = default`) then comes from the git config of the main instance; one set by hand in a repository's own `config` file counts only with `PUSH_FACTS` off. The main instance doesn't compute the hash of these commits again, for the same reason. A user who pushes gains nothing: they control the commits, not what git says about them, and the facts travel in the hook's own call, never through push options or the environment.

### Wake

An archive build for a signed-in user wakes a share that is scaled to zero (the build runs in the archive queue, the user already waits for it, and the build is heavier than starting a pod). An anonymous one never does, nor does a page view or a raw diff: they run in the pod only while the share's pods are ready, and else in the main instance, at the old cost. Anyone may read a public repository and ask for an archive of any of its commits, so waking for anonymous builds would let any visitor keep a share's pods running (bounded only by the heavy rate limit) and hold an archive worker for up to `WAKE_TIMEOUT` on each; a signed-in user is accountable, and the archive is cached once built. Waking for every view would also make the first view after `IDLE_TIMEOUT` wait up to `WAKE_TIMEOUT`; running locally keeps the main instance's cost bounded by what it was before Git pods. An operation that runs in a pod counts as git activity of the share, so a share in use keeps its pods.

### Streaming, timeouts and fallback

The pod streams git's output as it comes (a bundle too: `git bundle create -` writes to stdout, so no temporary file has to fit on the pod's `/tmp`); the main instance copies it to the response or to the archive storage, without buffering it. The pod answers its status with the first byte: an operation that fails before (an unknown commit: 404, mapped to `git.ErrNotExist`) gets its own status, a failure after it is a trailer, which the reader returns as an error at its end, so a cut-off archive is never stored. The caller's context (the request, or the archive build) bounds the operation in both: a client that goes away cancels the request to the pod, which kills git there. A pod runs at most `[git_pods] MAX_OPERATIONS` (default 4) operations at once and answers any more 503, so archives never queue up there or slow down the pushes it serves. A pod that can't be reached, or answers before any output with 503 (busy, starting), 401 (it refused the token, such as after a `TOKEN_KEY` change it hasn't picked up), 421 (it doesn't have the repository, such as a mount that doesn't match) or another 5xx, makes the main instance run the operation itself (logged as an error unless it was a 503), with the same function, so with Git pods off, for shares that aren't routed and while a share has no ready pod nothing changes. Both run the same image with the same `[git.config]`, so the output is the same bytes.

## Tokens

Only the main instances hold `[git_pods] TOKEN_KEY`. Each share's key is derived from it (HMAC of `gitpod-share:<share>`), and a Git pod gets only its own share's key, from its Secret, in the variable `GITDEPO_GIT_POD_SHARE_KEY` (a pod refuses to start with `TOKEN_KEY` or a key in its config). So a pod can sign tokens for its own share only: whatever runs in it can't reach another share's pod or hooks. The container runs `gitdepo git-pod` directly, not the image's entrypoint (which writes every `GITEA__` variable to the config file): `git-pod` writes the config file itself from the `GITEA__` variables, refusing any key in it, and removes the key variable from its environment before anything starts, so neither the config file nor the environment of git and the hooks (which run as the same user) hold a key.

Every request from a main instance to a Git pod carries a token (HS256, signed with the share's key) naming the share, the repository folder, the git service and a hash of the forwarded hook variables (`Gitdepo-Env`), with a random ID, valid for one minute (5 seconds of clock skew allowed) and checked when the request starts. A Git pod refuses a token for any other share, folder, service or variables, an expired one, one that claims to live longer than a minute, and one whose ID it has already taken. The IDs a pod took are kept in its memory until their tokens expire, so they are per pod: a token taken by one pod could be replayed, within its minute, to the pod's replacement after a restart or to the other pod during a rollout (`maxSurge: 1`). Tokens only travel between the main instances and the pods, inside the cluster. The relay works the other way with tokens of a different audience: the main instances take a relayed call only with a valid relay token, only for the hook routes, and only for a repository whose share is the token's (any other repository answers 403); a relay token for a share of a kind not in `SHARE_KINDS` is refused (401). The relay route answers 404 while `[git_pods] ENABLED` is off.

The relay path is on the main instances' HTTP port: keep `/api/git-pod/` out of the public ingress (it is useless without the key, but has no reason to be reachable from outside). Traffic between the main instances and the Git pods is plain HTTP inside the cluster; restrict it with a NetworkPolicy if the cluster enforces them.

## Settings

```ini
[git_pods]
ENABLED = true
; the kinds of shares that get Git pods: project, org_direct (an organization's repositories outside projects),
; personal (one share per user with repositories)
SHARE_KINDS = project
; required: the image of the Git pods (the same as the instances'), their StorageClass, the main instances' URL for
; the relay
IMAGE = ghcr.io/infinitedepo/gitdepo:<version>
STORAGE_CLASS = gitdepo-git-shares
; instead of STORAGE_CLASS: bind each PVC to the PersistentVolume <namespace>-<INSTANCE>-git-<share>, created by the operator
; (required with [repository] STORAGE_PROVIDER = azure)
PERSISTENT_VOLUMES = false
STORAGE_SIZE = 100Gi
MAIN_URL = http://gitdepo-http.gitdepo.svc:3000/
; at least 32 characters, the same in every main instance (from a Secret); never given to the Git pods
TOKEN_KEY =
; the namespace of the objects (default: the instance's own) and the value of their app.kubernetes.io/instance label,
; which starts their names: at most 16 characters, starting with a letter
NAMESPACE =
INSTANCE = gitdepo
PORT = 3000
RECONCILE_INTERVAL = 30s
; scale a share's Git pods to zero after this long without git traffic (0: never, else at least 10m), and how long a git
; request waits for them to start again
IDLE_TIMEOUT = 2h
; the same for personal shares (0: never, else at least 10m)
PERSONAL_IDLE_TIMEOUT = 15m
WAKE_TIMEOUT = 60s
; how many Git pods a share runs while it isn't scaled to zero (1 to 100); 2 or more for high availability
MIN_REPLICAS = 1
; 2 or more: a HorizontalPodAutoscaler per share from MIN_REPLICAS to this many pods on CPU, and a PodDisruptionBudget while more
; than one runs (0: off)
AUTOSCALE_MAX_REPLICAS = 0
AUTOSCALE_CPU_PERCENT = 80
; how many of the main instances' heavy operations (archives, raw diffs) one Git pod runs at once (1 to 256); the main
; instances run any more themselves
MAX_OPERATIONS = 4
; the hooks send what the push rules and branch rules need to know about a push, so the main instances check it without
; reading the repository (true or false); refused pushes and their messages are the same
PUSH_FACTS = false
; requests and limits of each Git pod's container (JSON); this is the default
RESOURCES = {"requests": {"cpu": "100m", "memory": "256Mi"}, "limits": {"memory": "2Gi"}}
```

The Git pods get the main instances' `[git.config]` (except `http.*` and `credential.*`, which serve outbound requests and may hold credentials) and `[git.timeout] CLONE` through their environment, so git behaves the same in both.

New repositories must be created in the by-id layout (`[repository] STORAGE_LAYOUT = by-id`) to be on a project, organization direct or personal share. While a share's pod isn't ready (just created, restarting), git answers `503` with `Retry-After: 10` and "This repository's Git server is starting, try again in a moment" (shown by git for a push).

## Pre-created PersistentVolumes

A StorageClass creates a new volume per PVC, so it can't reach a share gitdepo already created, such as an Azure Files share in an organization's account (`STORAGE_PROVIDER = azure`, which therefore requires this mode). A PersistentVolume pointing at it is cluster-scoped, and gitdepo never gets a cluster role: the operator creates the PVs (with Terraform, or once with cluster-admin rights), and the controller only claims them.

With `PERSISTENT_VOLUMES = true` the controller creates each share's PVC with `storageClassName: ""` and `volumeName: <namespace>-<PVC name>` (for example `gitdepo-gitdepo-git-p-12`: PVs are cluster-wide, so the name holds the namespace and the instance). While that PVC isn't `Bound` (the PV doesn't exist, belongs to another claim, or was lost), the share gets no Deployment or Service, an existing one is deleted, the controller logs a warning once (when the state changes), and *Site administration → Storage* lists the share under "Shares without Git pods" with the PV it waits for. Git for the share keeps running on the main instances. Once the PV is there, the next reconcile binds it and starts the pods. The PVC itself is kept, so it binds as soon as the PV appears.

`gitdepo admin git-pods pv-manifests` prints the PVs of every share of a kind in `SHARE_KINDS` that the controller makes a PVC for, and of every share of a kind taken off the list whose PVC it keeps (state `volume_kept` on the admin storage page), so a prune of a regenerated set never drops a volume in use; a kind that was never on gives no PVs, as YAML, to apply with `kubectl apply -f -` or to feed Terraform. It only reads the database and never calls the cluster. Each PV has `claimRef` set to the share's PVC (no other claim can take it), `persistentVolumeReclaimPolicy: Retain` (deleting a PVC or PV never deletes a project's data), the size `STORAGE_SIZE` and the NFS mount options the [mount check](storage-layout.md#git-on-nfs) requires:

- `STORAGE_PROVIDER = azure`: the `file.csi.azure.com` driver with the share's storage account (from `azure_storage_share`), its name in Azure (`<install id>-<share>` in a pool account) and `[repository.azure] RESOURCE_GROUP`. A share not ready in Azure yet is named in a comment and left out: run the command again later, for example from the same job that applies its output.
- `local`: the `nfs.csi.k8s.io` driver; `--nfs-server` and `--nfs-path` give the NFS export of the shares root, each PV takes the share's sub-directory.

Outside the cluster, set `[git_pods] NAMESPACE`. New shares (a new project, a project moved to another organization, an organization's or user's first repository with those kinds routed) need their PV too, so run the command after such changes or on a schedule; until then their repositories are served by the main instances.

## Helm

`gitPods.enabled: true` with `gitPods.existingSecret` (a Secret with `TOKEN_KEY`, `openssl rand -hex 32`) and `gitPods.storageClassName` sets the above, and adds a Role and RoleBinding for the instances' service account: `get`, `list`, `create`, `patch` and `delete` of PVCs, Services, Secrets (the shares' keys), Deployments, HorizontalPodAutoscalers and PodDisruptionBudgets, and `patch` of `deployments/scale`, in the release namespace, nothing else (no cluster-wide rights). `gitPods.shareKinds`, `gitPods.idleTimeout`, `gitPods.personalIdleTimeout`, `gitPods.wakeTimeout` and `gitPods.autoscale` set the settings above. RBAC can't limit a Role to labelled objects, so this lets the instances read and change **every** Secret, PVC, Service and Deployment of the namespace: install the release in a namespace of its own. (The admission policy below limits what they can create, change and delete, not what they can read.) The release name is `INSTANCE`, so it must be at most 16 characters. The StorageClass must be named `<release namespace>-…`. With `gitPods.persistentVolumes: true` (and no `storageClassName`) the PVCs claim pre-created PVs instead, see above.

`gitPods.admissionPolicy.enabled: true` also installs an example `ValidatingAdmissionPolicy` and binding (Kubernetes 1.30 or later; installing it needs cluster-admin rights). For requests of the controller's service account (creates, updates and deletes) it allows only objects with the controller's labels and named `<release>-git-<share>` after their `gitdepo.io/share` label (a share of a kind in `gitPods.shareKinds`), Opaque Secrets, PVCs of StorageClasses named for the release namespace (`ReadWriteMany`, never created bound to an existing volume or cloned from one, while an update may keep the volume the binder chose; with `persistentVolumes`, only claims of the PV `<release namespace>-<PVC name>` without a StorageClass), ClusterIP Services, and Deployments of the release's image that use only their own share's PVC and Secret (no other `valueFrom` than that Secret, no `envFrom`) and run non-root without a service account (other than `default`) or its token, workload identity, host namespaces or ports, privileges, added capabilities, init or ephemeral containers, with only emptyDir and PVC volumes. Through `deployments/scale` it allows only Deployments named `<release>-git-<share>` for a share of a kind in `gitPods.shareKinds`, scaled to at most `gitPods.minReplicas` pods (the autoscaler, which adds more, runs as the controller manager and isn't matched); autoscalers only of their own share's Deployment, from `gitPods.minReplicas` up to `gitPods.autoscale.maxReplicas`; budgets only with `maxUnavailable: 1` (no `minAvailable`, which could block a drain), selecting exactly their own share's Git pods. A Deployment the controller applies has no replica count of its own, so the policy allows one only up to `max(gitPods.minReplicas, gitPods.autoscale.maxReplicas)`, or an update that doesn't raise it. The policy is checked by the chart tests only as rendered text: run it on a cluster before relying on it.

[`examples/storage-git-pods-azurefile-nfs.yaml`](../helm/gitdepo/examples/storage-git-pods-azurefile-nfs.yaml) has StorageClasses for Azure Files NFS through csi-driver-nfs: each PVC gets the sub-directory named after it, so the Git pod sees the same data as the main instances, with `reclaimPolicy: Retain` (deleting a PVC never deletes a project's data) and the NFS options the [mount check](storage-layout.md#git-on-nfs) requires; the Git pods run that check at start too.

The Git pods have no database connection, so PgBouncer (`pgbouncer.enabled`, see [high-availability.md](high-availability.md#pgbouncer)) changes nothing for them: it sits between the main instances (and search pods) and PostgreSQL, and the Git pods reach the database only through the main instances' relay.

The Git pods meet the Restricted Pod Security Standard: non-root (UID 1000), `RuntimeDefault` seccomp, no privilege escalation, all capabilities dropped, a read-only root file system with emptyDirs for `/var/lib/gitea`, `/run/forgejo` and `/tmp`, and no service account token.

## Not yet

- Most of the main instances' own git work (rendered diffs, compare, history, blame, merges, web edits, moves) still runs in the main instances on their mount of the shares; only git over HTTP and SSH, archive builds, raw diffs and patches and raw files are routed, and with `PUSH_FACTS` the branch checks of a push (see [the main instances' git work](#the-main-instances-git-work)).
- Over SSH, git's own stderr (not the hooks' output, which is on the side band) reaches the client only when git ends, cut to its last 16 KiB.
- A node or zone that disappears without notice keeps its Git pods in the Service until Kubernetes marks the node not ready (about 40 seconds by default), so requests sent to them hang meanwhile, also with `MIN_REPLICAS` of 2 or more. The other pods keep serving, and nothing a push confirmed is lost.
- No drain hand-over for a share with one Git pod, `MIN_REPLICAS = 1` (a drain stops it; git answers 503 until the new pod is ready).
- An idle time of its own for an organization's direct share or a personal share: only projects have one ([idle time per project](#scale-to-zero-and-wake)). Sizing, alerts and the drain procedure for AKS are in the [production runbook](runbooks/aks-production.md).
- Git pods take no node selector or tolerations from the chart, so they schedule on any node that fits.
- The chart's Ingress still sends every path to the instances, `/api/git-pod/` included (an Ingress can't exclude a path portably): block it at the ingress controller.
- The PVs are not created by gitdepo (on purpose: no cluster role); `pv-manifests` prints them for the operator.
- A run on kind should cover: the chart with `gitPods.enabled` and the admission policy, the controller creating and deleting the objects (and the policy refusing a changed one), a push and a clone through a real Git pod with its hooks relayed, over HTTP and over SSH (built-in server and OpenSSH), a leader pod deleted during reconciliation, a project move switching pods, and with `persistentVolumes` a share without its PV (no pods, git on the main instances) that gets its pods once the printed PV is applied. For scaling: a share scaled to zero after a short `idleTimeout` (the admission policy allowing the scale), a clone and a push that wake it (the first request waits, none fails), a wake that times out on an image that never gets ready (503, `Retry-After`), a pinned project staying up, a long clone outliving `idleTimeout` without being scaled down, and with `autoscale` and metrics-server an autoscaler that scales a share up under load, its budget during a `kubectl drain`, and both gone before the scale to zero.
