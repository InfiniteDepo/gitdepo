# Bitbucket REST API

gitdepo answers a subset of the Bitbucket Data Center REST API, so scripts, IDE plugins and CI integrations written
for Bitbucket keep working after a move ([#653](https://github.com/InfiniteDepo/gitdepo/issues/653)). Paths, paging,
JSON shapes and errors follow Bitbucket Data Center **10.2**, the long-term support release;
`application-properties` reports version `10.2.11`.

The subset is served at the server root under `/rest/`, so a client configured with `https://<host>` works unchanged.
`/rest/api/1.0/...` and `/rest/api/latest/...` are the same.

## Supported endpoints

In the paths below, `{P}` is `/rest/api/1.0/projects/{projectKey}` and `{R}` is `{P}/repos/{repositorySlug}`.

| Endpoint | Answers |
| --- | --- |
| `GET /rest/api/1.0/application-properties` | `version` `10.2.11`, `displayName` `gitdepo`. Anonymous callers get it unless the site requires sign-in to view (`[service] REQUIRE_SIGNIN_VIEW`), as for the rest of the API. |
| `GET /rest/api/1.0/projects` | The projects you can see, by name. `name` narrows them by name. |
| `GET {P}` | One project. |
| `GET {P}/repos` | The repositories of the project you can see, by slug. |
| `GET {R}` | One repository, with its `http` and `ssh` clone links. |
| `GET {R}/branches` | The branches, by name; `orderBy=MODIFICATION` puts the newest commit first; `filterText` narrows them by name. |
| `GET {R}/branches/default` | The default branch; `204` for an empty repository, `404` if the configured default branch doesn't exist. |
| `GET {R}/default-branch` | The configured default branch (`id`, `displayId`, `type`), which may not exist yet. |
| `GET {R}/tags` | The tags, by name (or newest first with `orderBy=MODIFICATION`); `filterText` narrows them. `hash` is the tag object of an annotated tag and is left out for a lightweight one. |
| `GET {R}/tags/{name}` | One tag; the name may hold slashes. |
| `GET {R}/commits` | The commits reachable from `until` (the default branch by default) and not from `since`, newest first. `path` keeps the commits that change it; `merges` is `include` (default), `exclude` or `only`. |
| `GET {R}/commits/{commitId}` | One commit. |
| `GET {R}/compare/commits` | The commits reachable from `from` and not from `to` (the default branch by default), newest first; `path` and `merges` as for `commits`. |
| `GET {R}/browse[/{path}]` | At `at` (a commit or ref, the default branch by default): a directory's entries (`path`, `contentId`, `type` `FILE`/`DIRECTORY`/`SUBMODULE`, `size` of files), directories first, 500 by default; or a page of a file's `lines`, 5,000 lines by default and at most, each cut at 64 KiB. A binary file answers no lines and `binary: true`. `type=true` answers only `{"type": …}`, `size=true` only `{"size": …}`. |
| `GET {R}/files[/{path}]` | The paths of every file under the directory at `at`, relative to it. |
| `GET {R}/raw/{path}` | The file's content at `at`, served like the native raw endpoint (same headers, recorded as a download). |
| `GET {R}/commits/{commitId}/changes` | The files the commit changes compared with `since` (its first parent by default, the empty tree for a root commit): `type` `ADD`, `MODIFY`, `DELETE`, `MOVE` or `COPY` (with `srcPath` and `percentUnchanged`), `contentId`, `fromContentId`, `executable`, `nodeType`. |
| `GET {R}/changes` | The same between `since` and `until` (required). |
| `GET {R}/compare/changes` | The files `from` changes compared with `to`, from their merge base. |
| `GET {R}/commits/{commitId}/diff[/{path}]` | The diff of the commit (compared with `since`, as for `changes`), optionally of one path: `fromHash`, `toHash`, `contextLines`, `whitespace` and `diffs`, each with `source`, `destination` (left out for an added or deleted file), `hunks` of `segments` (`ADDED`, `REMOVED`, `CONTEXT`) of `lines`, and `truncated`. `contextLines` is 10 by default (at most 1,000), `whitespace=ignore-all` ignores whitespace, `srcPath` adds the path a file was renamed from. |
| `GET {R}/diff[/{path}]` | The diff between `since` and `until` (required). |
| `GET {R}/compare/diff[/{path}]` | What `from` changes compared with `to`, from their merge base. |
| `GET {R}/commits/{commitId}/builds?key=` | The latest build status of `key` on the commit. |
| `POST {R}/commits/{commitId}/builds` | Stores a build status (`key`, `state`, `url` required; `name`, `description`, `ref`, `parent`, `buildNumber` checked); `204`. Needs write access to the code. |
| `DELETE {R}/commits/{commitId}/builds?key=` | Removes the build status of `key`; `204`. Needs repository admin, as in Bitbucket. |
| `GET /rest/build-status/1.0/commits/{commitId}` | The latest build status of each key on the commit in every repository you can read (the first 100 of them by ID), newest first (`orderBy` `NEWEST`, `OLDEST` or `STATUS`), with `projectKey` and `repositorySlug` for repositories in a project. `commitId` must be a full commit ID. |
| `POST /rest/build-status/1.0/commits/{commitId}` | Stores a build status (`SUCCESSFUL`, `FAILED` or `INPROGRESS`, as the legacy API accepts) in the one repository you can write the code of whose **branch head** is the commit. `404` if there is none, `409` if there are several (a fork or a mirror with the same branch head: a status there could pass that repository's required checks); post to the repository endpoint then, as for any other commit. |
| `GET /rest/build-status/1.0/commits/stats/{commitId}` | The count of those build statuses per state. |
| `POST /rest/build-status/1.0/commits/stats` | The counts for up to 100 commits, keyed by commit ID. A read: `read:repository` is enough, and read-only maintenance allows it. |

Every other path under `/rest/` answers `404` with `com.atlassian.bitbucket.NoSuchEntityException` and a message that
points at the gitdepo API (`/api/swagger`). Later releases add editing a file (`PUT {R}/browse/{path}`); pull
requests; creating, moving and deleting projects and repositories; permissions; `branch-utils`; and repository search.

`/rest/build-status/latest/...` is the same as `/rest/build-status/1.0/...`.

## Build statuses

A build status is stored as a gitdepo commit status, so the commit and pull request pages, branch protection's
required status checks and auto merge see it: the `key` is the status context, `url` its target URL, `description` its
description. Posting the same key again replaces what the key shows. The states map both ways:

| Bitbucket | gitdepo |
| --- | --- |
| `SUCCESSFUL` | success |
| `FAILED` | failure |
| `INPROGRESS` | pending |
| `CANCELLED` | error |
| `UNKNOWN` | warning |

A status gitdepo itself marks skipped reads as `SUCCESSFUL`, since gitdepo's merge checks let it through; only
`SUCCESSFUL` passes a required check.

## Projects and repositories

A Bitbucket project is a gitdepo [project](projects.md) of an organization; a repository at the root of an
organization is not reachable through this API.

- **Project key:** the key the project was imported with by `admin bitbucket-import`. A project without one (made in
  gitdepo, or whose key two imported servers share) has the key `ORG~PROJECT`, upper case, for example
  `ACME~PLATFORM`. Keys are matched without regard to case; a key a project was imported with wins over a name.
- **Repository slug:** the repository's name in lower case.
- **Finding `KEY/slug`,** in this order:
  1. the repository imported from Bitbucket as `KEY/slug`, also after a rename or a move to another project (the
     answer then shows its current project and slug). This is the repository `/scm/KEY/slug.git` clones, so both
     always name the same one. If you can't see it, the answer is `404`, never another repository of that name;
  2. otherwise the repository named `slug` in the project the key names.

  A repository that took the name of a renamed imported one is reached through the project's `ORG~PROJECT` key.
  Two servers imported with the same `KEY/slug` map to neither, as for `/scm`.
- **IDs:** a project's `id` is the gitdepo project ID, a repository's `id` the repository ID.
- `public` of a project is always `false`: gitdepo has no anonymous access for a whole project, each repository
  decides. `public` of a repository is true for a public repository of a public organization.
- `links.self` points at the gitdepo page, `links.clone` at gitdepo's clone URLs.

## Known differences from Bitbucket

- `hierarchyId` is derived from the repository ID (or, for a fork, its parent's ID), not Bitbucket's random value.
- `public` of a project is always `false`; `public` of a repository follows gitdepo's visibility, not a per-repository
  anonymous-access flag.
- A tag's `hash` is left out for a lightweight tag instead of being `null`.
- Commit `author` and `committer` carry `name` and `emailAddress` only, never a linked user.
- Build statuses keep only `key`, `state`, `url` and `description`: `name` reads back as the key, and `ref`, `parent`,
  `buildNumber`, `duration` and `testResults` are checked but not stored. `createdDate` is when the current state was
  posted.
- The legacy build-status API stores a status per repository, not per commit: `POST` reaches only a single repository
  whose branch head is the commit, and `includeUnique` of the stats is ignored.
- `browse` ignores `blame` and `noContent`; `raw` ignores `markup` and serves the file as is.
- The diff endpoints answer JSON only, never the plain-text diff; `autoSrcPath`, `withComments`, `filter` and
  `avatarSize` are ignored, and `fromRepo` (comparing with a fork) answers `400`.
- A diff line of an added file has `source` 0. A diff answer holds at most 10,000 raw lines of `git diff` output,
  file headers and hunk headers included (Bitbucket counts 10,000 diff lines), of at most 100 files, and a file at
  most the instance's `[git] MAX_GIT_DIFF_LINES` lines of `MAX_GIT_DIFF_LINE_CHARACTERS` characters; anything cut is
  marked `truncated`.
- A page of a file's lines also ends early once it holds 5 MB of text (`nextPageStart` points at the rest).

## Paging

Lists take `start` (from 0) and `limit` (25 by default, at most 1,000; a larger value is cut to 1,000) and answer
Bitbucket's page: `size`, `limit`, `isLastPage`, `values`, `start` and, when there are more, `nextPageStart`.

## Authentication and permissions

The same as the native API: an access token as `Authorization: Bearer <token>`, or Basic with the user name and the
token as the password, as Bitbucket clients send an HTTP access token. Token scopes apply as in the native API: project
lists and project pages need `read:organization`, repositories and everything in them `read:repository` (the project's
repository list needs both). A token limited to public repositories sees only those.

Every endpoint makes the native API's permission checks. A project or repository you can't see answers exactly like
one that doesn't exist: the same `404` and body (`Project KEY does not exist.` with `NoSuchProjectException`,
`Repository KEY/slug does not exist.` with `NoSuchRepositoryException`). Branches, tags, commits, files,
diffs and reading build statuses need read access to the repository's code.

Build status writes need write access to the code (deleting one needs repository admin), the `write:repository` scope
and an **access token** (or an Actions job token): a password, also as Basic, and reverse-proxy authentication answer
`401`, since a browser can send those by itself. They go through the native permission checks for each repository, so a
token limited to public or specific repositories, a job token (its own repository only) and archived organizations
behave as in the native API. Diffs, changes, compare, `files` and `POST …/commits/stats` count against the heavy
rate-limit class (`[rate_limit.heavy]`), like the native diff endpoints.

## Errors

Errors use Bitbucket's shape, also those of authentication, token scopes and rate limits:

```json
{"errors": [{"context": null, "message": "Repository ENG/example-repo does not exist.", "exceptionName": "com.atlassian.bitbucket.repository.NoSuchRepositoryException"}]}
```

`401` and `403` carry `com.atlassian.bitbucket.AuthorisationException`, `429` the rate limit's `Retry-After` header.

## Upgrade notes

- **The name `rest` is reserved:** an existing user or organization named `rest` keeps its account, but its web
  paths under `/rest/` now reach this API. The server logs a warning naming such an account at startup; rename it.
- **`refs/pull-requests/<n>/from`** ([#654](https://github.com/InfiniteDepo/gitdepo/issues/654)) is created when a
  pull request is opened, updated or imported. Pull requests from before the upgrade get it on their next push; to
  add it to all of them now, run `forgejo doctor check --run pull-request-refs --fix` (it walks every repository).
