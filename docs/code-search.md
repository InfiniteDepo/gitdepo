# Code search

gitdepo indexes the code of repositories with one of three indexers, chosen with `[indexer] REPO_INDEXER_TYPE`:
`bleve` (the default, files on the instance), `elasticsearch` and `zoekt` (exact and regular-expression search over
several branches). Search is on the explore page, a user's or organization's profile, each repository, the API
(`GET /repos/{owner}/{repo}/search/code`) and the MCP server.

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
