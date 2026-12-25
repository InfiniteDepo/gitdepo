# Code search

gitdepo indexes the code of repositories with one of three indexers, chosen with `[indexer] REPO_INDEXER_TYPE`:
`bleve` (the default, files on the instance), `elasticsearch` and `zoekt` (exact and regular-expression search over
several branches). Search is on the explore page, a user's or organization's profile, each repository, the API
(`GET /repos/{owner}/{repo}/search/code`) and the MCP server.

## Symbols (zoekt)

With zoekt, indexing also records the definitions of each file: functions, methods, types, structs, classes,
interfaces, enums and constants (variables at the top level) for Go, TypeScript, JavaScript (with JSX/TSX), Python and Java.
They are what "Go to definition" will look up; for now the lookup is a service function
(`codesearch.FindDefinitions`), not yet a query keyword or a page. bleve and Elasticsearch store no symbols, and a
lookup with them is refused.

- **How symbols are found.** A pure-Go extractor (`modules/indexer/code/symbols`) reads the indexed file: Go with
  the standard Go parser, the other languages line by line with regular expressions, taking the enclosing class from
  the indentation. It needs no external program, and zoekt never runs a `universal-ctags` it finds on the `PATH`.
  The line-based extractors find definitions in conventionally formatted code and can miss or mistake one in unusual
  code, so lookups are marked **search-based**, as opposed to precise answers from an uploaded code index (later).
- **Limits.** Files over 1 MiB and lines over 1,000 bytes (minified code) get no symbols, a file keeps at most
  5,000, and one repository index run extracts from at most 256 MiB or for 5 minutes; past that, files are still
  searchable but without symbols.
- **Lookup.** A name is an identifier and is matched whole and case-sensitively, on the default branch. It goes through
  the same readable set and live permission check as code search, in one repository or across every repository the
  viewer may read the code of; a name shorter than 3 characters is refused over more than 100 repositories, as a
  regular expression without a literal is.
- **Upgrade.** The zoekt index format version went up with symbols, so an existing zoekt index is rebuilt once at
  start. A search pod clears its old index but doesn't populate itself: run **Reindex all repositories** after
  upgrading the pods.

## Deleted, trashed and moved repositories

Index entries belong to a repository ID, never to its name.

- **Deleted for good:** the repository's entries are dropped from the index once its row is gone. The drop goes
  through the `code_indexer` queue, which retries it until the indexer accepts it.
- **In the trash:** the entries are dropped as well when the repository is moved to the trash, not just hidden in
  the results. This way nothing about a trashed repository can reach a result, a total or a language count,
  whatever the search path or the indexer. A restore indexes the repository again from scratch, which is rare
  enough that the extra work doesn't matter.
- **Renamed or transferred:** the entries stay with the repository. Search decides on every query which
  repositories the caller may read, so after a transfer the repository's code is found only by people who can read
  it at its new place. A new repository that takes the old name has a new ID and none of the old entries.

### The ledger, and why a crash leaves nothing searchable

Each repository's code status row (`repo_indexer_status`, indexer type 0) is a ledger entry: the indexer writes it
*before* the repository's first document, and deletes it only *after* the documents are gone from the index.
Deleting or trashing a repository leaves the row in place and queues the repository. The queue worker finds the
repository gone or trashed, drops its documents from the index, and only then deletes the status and branch rows.

If the instance stops between the delete and the queue push, or the indexer keeps failing, the row remains. The
`purge_code_index_orphans` cron task (every hour, and at start) queues every repository with such a row again:
one that is gone or in the trash. This works the same way with bleve, Elasticsearch and zoekt, because each of them
drops a repository through the same `Delete` call.

The same task also asks the index itself which repositories it holds documents of (zoekt: the shard files, bleve:
the repository IDs in the index, Elasticsearch: an aggregation on `repo_id`), and queues every one that is gone or
in the trash. This catches documents the ledger lost track of: a purge that dropped the ledger row but not every
document, or an index restored from an older backup. **Reindex all repositories** runs the same check. Documents of
a repository that still exists are not leftovers; a reindex of that repository rebuilds them.

## Reindex and purge

Site administrators find these actions under **Site administration → Monitoring → Code search**:

- **Reindex repository** (`owner/name` or `owner/project/name`) and **Reindex all repositories** drop each repository
  from the index and index it again from scratch, one repository at a time in the queue. A repository's results stay
  searchable until its own turn.
- **Purge deleted repositories** queues every deleted or trashed repository that the ledger or the index still
  lists. It runs the same work as the hourly cron task.

The page shows the progress: the number of repositories to index, the ones indexed at a commit, the ones waiting in
the queue of the instance that answered, and the deleted ones still to drop.

The API has the same actions (`admin` token scope, site administrators only):

| Request | What it does |
| --- | --- |
| `GET /api/v1/admin/code_search` | the state: `type`, `available`, `repositories`, `indexed`, `queued`, `orphans` |
| `POST /api/v1/admin/code_search/reindex?repo=owner/name` | reindexes one repository (404 if there is no such repository) |
| `POST /api/v1/admin/code_search/reindex` | reindexes every repository that isn't empty or in the trash |
| `POST /api/v1/admin/code_search/purge` | queues the deleted and trashed repositories that are still in the index |

The POST requests answer `202` with `{"queued": n}`; all of them answer `404` while code search is off.

Every reindex and purge started by an administrator is in the audit log: `admin.code_search.reindexed` (target:
the repository, or "all repositories") and `admin.code_search.orphans_purged` (with the number of repositories
found). Both are recorded before anything is queued, and nothing is queued when the entry can't be written.

## Search pods

By default every instance keeps its own index (`REPO_INDEXER_PATH`), which is what a single binary or an install
without Kubernetes should use. On a large installation the index can live on dedicated **search pods** instead:

```ini
; on every instance that serves users
[indexer]
REPO_INDEXER_ENABLED     = true
REPO_INDEXER_TYPE        = zoekt
REPO_INDEXER_SEARCH_PODS = http://search-0.search:3000,http://search-1.search:3000

; on each search pod
[indexer]
REPO_INDEXER_ENABLED    = true
REPO_INDEXER_TYPE       = zoekt
REPO_INDEXER_SEARCH_POD = true
REPO_INDEXER_PATH       = /var/lib/gitdepo-index/zoekt
```

A search pod is a gitdepo instance with the same database, `SECRET_KEY` and `[queue]` as the others; the Helm chart
runs them as a StatefulSet with a volume each (`ha.indexer.searchPods`) and a PodDisruptionBudget that lets a drain
take down one pod at a time. An instance or pod with an empty or the built-in default `SECRET_KEY` refuses to start.

- **Who holds what.** A repository is on the pod at position `ID % n` of `REPO_INDEXER_SEARCH_PODS`. The order of the
  list matters, and so does its length: after adding or removing a pod, or replacing a pod's volume, run **Reindex
  all repositories**.
- **Indexing.** The instances run the `code_indexer` queue and hand each repository to its pod, which indexes it
  and writes the index state (`repo_indexer_status`, `repo_indexer_branch`) in the database. A pod doesn't consume
  the queue itself and doesn't populate an empty index on its own.
- **Searching.** An instance decides which repositories the searcher may read, exactly as without pods, and sends
  each pod only its own of them. A pod with none of them isn't asked (an empty list never means "every
  repository"). The answers are merged: totals and language counts add up, results are ordered by score (equal scores by
  repository, file and position, so a page is the same on every request) and then paged. A pod that answers about a repository it wasn't asked about fails the search, and every result is checked
  against the live permission again, so a repository the searcher can't read is never shown nor counted, whatever
  the number of pods.
- **Limits.** Each pod runs at most 2×CPU searches at once and answers busy past that; the instance then answers
  busy too (web message, API 503). The regular-expression guards are checked on the instance, over the whole set.
- **Requests** between instances and pods are signed with a key derived from `SECRET_KEY` over the pod's host, the
  action and the body, and must be at most a minute old. A search waits 30 seconds at most, the index run of one
  repository 30 minutes; the "is the index available" check asks every pod at once, waits 2 seconds and keeps its
  answer for 5 seconds. They use plain HTTP inside the cluster. The Helm chart adds a NetworkPolicy that lets only the gitdepo
  instances reach the pods' port (`ha.indexer.searchPods.networkPolicy.enabled`, on by default; it takes effect
  only where the cluster's network plugin enforces NetworkPolicies). TLS between instances and pods is an option
  for later.
- **Leftovers.** The hourly check lists the repositories of every pod; a pod that doesn't answer fails the check,
  which runs again an hour later. Documents a pod holds of a repository that belongs to another pod (left over
  after the number of pods changed) are deleted on that pod right away.

### Sizing

- **Disk:** the zoekt index takes about **3–3.5 times the source it holds** (the files of the indexed branches, not
  the git history). Size each pod's volume for its share (`total / pods`) with room to grow.
- **Rebuild:** a full rebuild of a large installation (20,000–60,000 repositories) takes an estimated **3–6 hours**,
  spread over the pods. During **Reindex all repositories** each repository's results stay searchable until its own
  turn, but a pod whose volume was replaced answers for none of its repositories until they are indexed again.
- **Memory and CPU:** zoekt maps the shards into memory; give each pod memory for the hot part of its index and the
  CPUs its searches need (2 searches per CPU at once).

### Not done yet

- A pod reads the repositories from the repository volume, which it mounts. Fetching through the instances'
  internal API, so that indexing never wakes a scaled-to-zero project (#651), is still to do.
- Two index sets (blue/green), so that a full rebuild doesn't take search down, are still to do: the index state in
  the database is shared by all pods of one set.
- A load test at the target size.
