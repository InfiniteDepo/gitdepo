# Git repositories in Azure Blob Storage (experiment)

**Experimental, and not usable for a site yet.** The Git pods can serve repositories from blob storage, but the main
instances can't: see [what is missing](#what-is-missing). Nothing turns it on; the main instances never ask a Git pod
for a repository in blob storage. For high availability on the storage gitdepo supports today, set
[`[git_pods] MIN_REPLICAS`](git-pods.md#autoscaling-and-disruption-budgets).

The aim is Git pods without a shared disk: any number of pods serve a repository, each from its own disk, and any of
them can go at any time.

## Layout

| gitdepo | Azure |
| --- | --- |
| organization | a storage account |
| repository (in a project or not), and its wiki | a container `repo-<id>`, `repo-<id>-wiki` |
| project | nothing: moving a repository between projects moves no data |

A container holds:

- `packs/pack-<hash>.pack` and `.idx`: git packs, never changed once written;
- `state.json`: the refs, HEAD, and the packs that hold everything the refs reach.

Microsoft publishes no bandwidth limit per container.

### Limit: storage accounts per subscription

**Azure allows 250 storage accounts per region in each subscription by default, and up to 1,000 on request**
([Microsoft's limits](https://learn.microsoft.com/en-us/azure/storage/common/scalability-targets-standard-account)).
With an account per organization, that is the most organizations one subscription can hold in a region:

- every storage account in the subscription and region counts, also those of other applications; an organization
  counts from its first repository on;
- ask for a higher quota before the limit is near: at the limit, no account can be created for another organization's first repository;
- beyond it, organizations have to share accounts, or go to another subscription or region.

For Azure Files, gitdepo handles this with `[repository.azure] ACCOUNT_LIMIT` (default 250) and `POOL_ACCOUNTS`: at the
limit new organizations go to the shared pool accounts, or wait if there are none
([storage layout](storage-layout.md)). Accounts for blob storage are to follow the same rule, and count toward the same
limit. Containers aren't limited in number, so repositories don't add to it.

### Lifecycle (planned)

Not built yet; the rules the provisioning is to follow:

- **An organization is created:** nothing happens in Azure, so an empty organization uses no storage account.
- **An organization's first repository is created:** its storage account is created in the background, as
  `services/azurestorage` does for Azure Files. The repository waits for it, as for a new share today.
- **A repository is created:** its container is created before the repository can be used, and its wiki's with the wiki.
- **A repository moves to another project** of its organization: nothing happens in Azure.
- **A repository, or a project with its repositories, moves to another organization:** the data is copied to a new
  container in the new organization's account, since Azure can't move a container between accounts. The packs never
  change, so they are copied while the repository is in use; then pushes are held (`repo_write_<id>`), the packs added
  meanwhile and `state.json` are copied, and the repository is switched over. The old container is kept for the
  retention time of storage moves, for a rollback.
- **A repository or organization is deleted:** its container or account goes when it is purged from the trash, never
  before.

## How it works

`gitdepo git-pod --blob` keeps the copies in the share's directory, which must be on the pod's own disk.

- **Every request** first reads `state.json` with the ETag the pod's copy has. Unchanged: git runs on the copy.
  Changed: the pod downloads the packs it doesn't have and sets the refs. So a clone or fetch always sees every push
  that was stored before it started, whichever pod took it.
- **A push** runs git as usual. Once the main instance has accepted all of it, and before git locks any ref, the
  `pre-receive` hook has the pod upload the push's objects as one pack; a refused push uploads nothing, and a failed
  upload refuses the push. When git is about to change its refs (the `reference-transaction` hook, state `prepared`),
  the pod replaces `state.json` on the condition that its ETag hasn't changed. If it has, the pod reads it again: a push
  to another branch goes on, a push to the same branch is refused and the client fetches first. Only then does git
  change the pod's copy and tell the client. A ref update that `pre-receive` didn't see gets its pack uploaded then.
- **A push that fails after its answer has begun:** git sends keepalives while a push takes longer than its
  `receive.keepAlive` (5 seconds) to store, so the answer is under way when the push loses to another pod's, storing
  it fails or the pod dies, and git then ends it without its report. The main instance ends it as git's protocol
  expects: an error in the side band (an `ERR` line for a client without one) and a flush, after filling up a packet
  that git stopped in the middle of. The client stops at once with "the branch or tag was changed by another push:
  fetch first, then push again", or "the push was interrupted and may not be stored: fetch, then push again". Over
  SSH, git's end closes the session, and the client sees the reason on stderr. An answer that git completed is never
  changed.
- **A pod that dies** before `state.json` is replaced has changed nothing; an unused pack may stay in the container. One
  that dies after has stored the push, although its client saw an error: fetching shows it. A starting pod empties its
  directory, since a killed git leaves lock files.
- **The default branch** is `head` in `state.json`, and git runs no hook when it changes. So
  `gitrepo.SetDefaultBranch` asks a Git pod of the share (`POST /head`, with a token for that alone, which covers the
  branch and the container) to replace `state.json` with only its `head` changed, on the same ETag condition and with
  the same tries as a push: neither undoes the other. It is stored before the main instance hears that it worked. A
  pod that can't be reached is asked again (another pod, as the Service picks it), since setting the same branch
  again changes nothing; so a change whose answer was lost is no error. The branch need not exist yet. The name is
  checked on both sides. Every pod's copy takes the new `HEAD` at its next request, like the refs, so the next clone
  from any pod checks it out. A pod started without `--blob` refuses it.
- **Credentials:** the pods have no Azure identity. Each request carries a SAS for its one container, covered by the
  request's token. It is never passed to git.

### The pod's disk

The copies take at most `--blob-cache-size` (default 50 GiB). Before a download, and after each request, the pod removes
the copies that were unused for longest until the rest fits. One that a request uses is never removed. A removed
repository is downloaded again when it is next used, also one removed from outside the pod. When the copies in use
leave no room, or a repository is larger than the cache, the request gets a 503 and the pod goes on.

Set it below the size of the volume: running pushes write their objects before they are counted, and the kubelet evicts
a pod whose `emptyDir` outgrows its `sizeLimit`.

## What is missing

- **The main instances read the share.** Web pages, the API, MCP, merges, web edits, branch protection (which reads a
  push's objects before they are stored), indexing, archives and maintenance all need the repository on their disk.
- Creating the accounts and containers, issuing the SAS, moving existing repositories in, and the Helm chart.
- Renaming a branch, also the default one: apart from changing `head`, every step still reads or changes the
  repository on the main instance's disk (#802).
- Changing the default branch doesn't wake a share whose pods are scaled to zero: it fails until something else, such
  as a push, has woken them. It also fails if no pod answers in three tries, although the last one may have stored it.
- Merging small packs: each push adds one, so a busy repository gets slower until something repacks it, and nothing
  removes unused packs.
- A SAS must outlive the request that carries it: a long push needs one that is valid long enough.
- Tests against Azure itself, and any measurement of speed.

LFS isn't affected: its objects are in the `[lfs]` storage, which can be Azure Blob Storage already.

## Tests

`cmd/git_pod_blob_test.go` runs Git pods as processes of their own, each on its own directory, against
[Azurite](https://github.com/Azure/Azurite) (skipped without `TEST_AZURITE_URL`). The pods reach Azurite through a
proxy of the test, which kills a pod (with its git and hooks) at a chosen request: before its pack is uploaded, before
`state.json` is replaced, and after that but before the client is answered. It also cuts downloads and answers off,
and holds a pack upload back or fails it. `TestBlobPodsSlowPushFails` holds a push back past git's `receive.keepAlive`
and lets it fail in each of these ways, over HTTP and (through `ext::` remotes) as over SSH.
`modules/gitblob` has unit tests that need no Azurite.

```sh
npx -y -p azurite@3.37.0 azurite-blob --inMemoryPersistence --skipApiVersionCheck --blobHost 127.0.0.1 &
TEST_AZURITE_URL=127.0.0.1:10000 go test -tags 'sqlite sqlite_unlock_notify' ./cmd -run TestBlobPods -v
```
