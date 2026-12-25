# Code search

gitdepo indexes the code of repositories with one of three indexers, chosen with `[indexer] REPO_INDEXER_TYPE`:
`bleve` (the default, files on the instance), `elasticsearch` and `zoekt` (exact and regular-expression search over
several branches). Search is on the explore page, a user's or organization's profile, each repository, the API
(`GET /repos/{owner}/{repo}/search/code`) and the MCP server.

## Query syntax

The same query language works on every search page, `GET /search/code`, `GET /repos/{owner}/{repo}/search/code`
(without `ref`) and the MCP `code_search` tool.

| Syntax | Meaning |
| --- | --- |
| `foo bar` | the text `foo bar`, spaces included (exact mode); in union and fuzzy mode any of the words |
| `"foo bar"` | a literal; `\"` and `\\` inside are a quote and a backslash. In exact mode a quote that isn't one (`"use strict";`) is text |
| `/fo+\s+bar/` | a regular expression (RE2 syntax); `\/` is a slash. In exact mode one that isn't valid (`/* comment */`) is text |
| regex mode | the whole query but its filters is one regular expression, wherever the filters stand (`func lang:go \w+` is `func \w+`); escape a colon that starts it like a filter (`type\:\w+`) |
| `a AND b`, `a OR b`, `NOT a`, `( )` | operators (uppercase); without one, parentheses are part of the text, so `if (x)` is searched as written |
| `repo:REGEX`, `-repo:REGEX` | repositories whose `owner/name` or `owner/project/name` matches (any case); several `repo:` match any of them |
| `file:REGEX` (`path:`), `-file:REGEX` | files whose path matches; several `file:` must all match |
| `lang:NAME` | files of a language (`go`, `golang`, `Go` and other aliases); several match any of them |
| `case:yes`, `case:no` | case sensitivity. By default a literal with an uppercase letter matches case-sensitively, a regex never does |
| `branch:NAME` (`rev:`) | an indexed branch instead of the default branch |
| `type:file` | the terms match file paths, not the content (`type:symbol` is not supported yet) |

Filters apply to the whole query: they go at its top level, also beside an `OR` (`a OR b lang:go` searches Go
files for `a` or `b`), never inside parentheses or after `NOT`, and a query needs a term that isn't negated. A query holds at most 16 terms and filters, nested at most 4 levels deep, in 256 characters.

- **Permissions.** `repo:` only narrows the repositories the searcher may read, decided as described below: it
  never widens them, so a repository the searcher can't read gives the same empty answer as one that doesn't exist.
  A query whose `repo:` filters leave no repository searches nothing.
- **Regular expressions.** Every regular expression of the query must hold a literal of at least 3 characters when
  the search covers more than 100 repositories, counted after `repo:` narrowed them.
- **Branches.** `branch:` searches one repository (a repository page, or a query whose `repo:` filters leave one):
  the index knows each default branch under no name, which would be a different branch in every repository.
- **Facets.** The result pages count the matching files per language and, with zoekt, per repository (at most 20,
  each checked against the live permission); a click replaces the query's `lang:` or `repo:` filters with its own, a
  second click removes it. The counts of bleve and Elasticsearch cover every match; zoekt's cover the first 1,000
  matching files (the reachable window), and when more files match the page says "Counts in the first 1000 matching
  files". Only the pages that show them count: an API or MCP search builds the matches of its page only.
- **Naming repositories.** `repo:` is matched against the repositories the searcher may read; a filter with a literal
  part (`repo:^org/api$`) reads the repositories holding it in one query, any other (`repo:.*`) reads them all.
- **bleve and Elasticsearch** search the plain terms (one as written, several as any of them), `lang:` (the first
  one) and `branch:`; the other parts (`AND`, `NOT`, regular expressions, `file:`, `-file:`, `case:`, `type:file`)
  are left out and named on the page and in the API header `X-Search-Ignored`. `repo:` works with every indexer.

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
