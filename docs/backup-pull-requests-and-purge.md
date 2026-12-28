# Pull request exports and removing rewritten objects

Part of the backup design of issue #652. A repository's git data comes back from its bundles or a snapshot; this page
covers what git can't carry (its pull requests) and how to remove objects that a user rewrote out of history.

## Pull request exports

`gitdepo admin pull-export --repo owner/[project/]name -o prs.json` and `GET /api/v1/admin/repos/{id}/pulls/export`
(site administrators; the token needs the admin and repository scopes) write one JSON document, format
`gitdepo.pull-requests`, version 1. It holds, for every pull request of the repository:

- number, title, description, state, author, timestamps, labels and milestone (labels and milestones by name);
- base and head branch, merge base, merge state and merge commit, the merger;
- the timeline: comments, inline comments with their anchor (file, line, range, commit, diff hunk) including outdated
  ones, review comments, and the events that need no other row (closed, reopened, title, branch, labels, milestone,
  assignees, pushes, merge queue and auto-merge entries). Cross references, dependencies, tracked times and project
  boards are left out: they point at rows the document doesn't carry;
- reviews and review requests of users, with their state (official, stale, dismissed); team requests are left out;
- tasks, linked to the comment they were made from;
- the head commit of `refs/pull/<n>/head`, and `refs_bundle`, a git bundle of these refs with only the objects no
  branch or tag reaches (its prerequisites are in the repository's own bundles).

Users are named by ID and name. Reactions and attachments are not exported yet.

`gitdepo admin pull-import --repo owner/name -i prs.json` and `POST /api/v1/admin/repos/{id}/pulls/import` restore a
document into a restored repository (its branches and tags must be there first):

- pull requests keep their numbers, timestamps and authors. A user is matched only when both ID and name are the
  same here (a name alone may be another person); anyone else becomes the ghost user, with their name kept as the
  original author, which the timeline shows. A post the document gives an original author always gets the ghost user;
- a pull request from a fork keeps the fork as its head repository when that fork exists here under the same full
  name, otherwise it has none; it never takes the base repository's branch of the same name;
- a number the repository already uses is skipped, so an import can run again;
- `refs/pull/<n>/head` is set from the bundle or the repository; `missing_heads` lists the pull requests whose head
  commit is in neither;
- missing labels and milestones are created;
- the restored pull requests are added to the issue search index.

Both are recorded in the audit log (`repo.pulls.exported`, `repo.pulls.imported`).

## Removing rewritten objects

gitdepo doesn't rewrite history. Once the user has rewritten it (and force-pushed every branch, tag and pull request
head that held the objects), `gitdepo admin secret-purge --repo owner/name --object <id> [--object <id>…]` or
`POST /api/v1/admin/repos/{id}/secret-purge` with `{"objects": [...], "dry_run": false}` removes them from the places
gitdepo keeps them, in this order:

1. `storage_move`: while the repository is being moved to other storage a real run is refused (409), since the move
   copies objects without the write lock; the dry run says so;
2. `reflog`: every reflog entry is expired;
3. `trial_merge_refs`: merge queue build branches (`refs/heads/merge-queue/…`) and `refs/pull/<n>/merge` refs that
   reach an object are deleted;
4. `retired_packs`: the keep files of packs that hold an object are removed, then `git gc --prune=now` drops every
   unreachable object, loose, packed or in cruft packs;
5. `kept_move_copies`: the old copies that finished storage moves keep for a rollback are removed (that move can't be
   rolled back any more); a copy a rollback is filling right now stays, and the purge is then not complete;
6. `pack_cache`: the repository's cached packs (`[git.cache]`) are removed, on the instance that runs the purge only;
7. `archives`: the stored archives are deleted, and built again when asked for;
8. `snapshots`: the snapshots that hold the repository are listed (see [project snapshots](backups.md#project-snapshots)):
   the ones gitdepo took, of any share the repository was on, and the share's snapshots taken by someone else. A real
   run flags the repository in every snapshot gitdepo took (and, for a repository a restore created, the repository it
   was restored from), so a project restore skips it there and never brings the objects back. No snapshot of the share
   is taken while this step runs. They still hold the bytes until retention deletes them, or `gitdepo admin project-snapshot delete`
   does, so the purge is not complete while one is left, nor while the share has snapshots gitdepo didn't take (delete
   those in Azure). Without a provider that takes snapshots the step says to check the volume's own snapshots;
9. `export_chains`: the repository's bundles (see [backups](backups.md)) are listed; any of them may hold the
   objects. With `--drop-export-chains` / `"drop_export_chains": true` a real run deletes every one, file and row,
   newest first, and any file in the repository's bundle folder that no bundle names; the next scheduled export
   writes a new full bundle. A real run waits for a bundle being written and holds new ones back until it ends.
   Without the flag, or when a bundle can't be deleted, the purge is not complete. The outcome entry counts the
   deleted bundles (`counts.bundles_deleted`).

It is a dry run unless `--run` (CLI) or `"dry_run": false` (API) is given: the report then says what each step would
touch. For each object it lists `referenced_by`, the refs other than trial-merge refs that still reach it: the purge
can't remove an object while they do. At the end it runs `git cat-file -e` for every object, and `complete` is true
only when it fails for all of them. A real run holds the repository's write lock exclusively, so no push runs during
the `gc`. Every run is recorded in the audit log before it changes anything (`repo.objects.purged`, with the object
IDs and `dry_run`): a purge that can't be recorded doesn't run. A real run also records its outcome
(`repo.objects.purge_finished`, with `complete`).

The wiki repository, forks and copies outside gitdepo (clones, mirrors, earlier pull request exports) are not
covered. Project snapshots of a purged repository are flagged and never restore it, but its wiki is not purged: a project
restore with wikis (see [restoring a project](backups.md#restore-a-project-from-a-snapshot)) can bring back wiki history removed since, which is why it
restores wikis only when asked to.
