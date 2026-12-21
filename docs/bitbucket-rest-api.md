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

Every other path under `/rest/` answers `404` with `com.atlassian.bitbucket.NoSuchEntityException` and a message that
points at the gitdepo API (`/api/swagger`). Later releases add files, diffs and compare; build status (current and
legacy `build-status/1.0`); pull requests; creating, moving and deleting projects and repositories; permissions;
`branch-utils`; and repository search.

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
`Repository KEY/slug does not exist.` with `NoSuchRepositoryException`). Branches, tags and commits need read access
to the repository's code.

## Errors

Errors use Bitbucket's shape, also those of authentication, token scopes and rate limits:

```json
{"errors": [{"context": null, "message": "Repository ENG/example-repo does not exist.", "exceptionName": "com.atlassian.bitbucket.repository.NoSuchRepositoryException"}]}
```

`401` and `403` carry `com.atlassian.bitbucket.AuthorisationException`, `429` the rate limit's `Retry-After` header.

## Upgrade notes

- **The name `rest` is reserved:** an existing user or organization named `rest` keeps its account, but its web
  paths under `/rest/` now reach this API. The server logs a warning naming such an account at startup; rename it.
