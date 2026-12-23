# MCP server

gitdepo serves the [Model Context Protocol](https://modelcontextprotocol.io) at `/api/mcp`, so AI assistants and
agents can read and change code and pull requests with the permissions of the user whose token they use
([#656](https://github.com/InfiniteDepo/gitdepo/issues/656)).

OAuth client registration through Client ID Metadata Documents and rules file validation follow.

## Connecting

- **Transport:** streamable HTTP, stateless: every request is a `POST /api/mcp` on its own, so any instance behind a
  load balancer can answer it without sticky sessions. `GET` and `DELETE` answer `405`. Answers are
  `application/json`. Protocol versions are negotiated by the official Go SDK (`github.com/modelcontextprotocol/go-sdk`),
  from `2026-07-28` down to the older ones. Request bodies are capped at 16 MiB (a commit of 10 MiB sent as base64 fits).
- **Authentication:** a bearer token in the `Authorization` header (`Bearer <token>` or `token <token>`):
  - a personal, organization, project or repository access token;
  - an OAuth2 access token of an OAuth2 application registered in gitdepo (user settings → Applications);
  - an authorized integration's token or an Actions job token (`GITEA_TOKEN`).

  A password, a session cookie or a reverse proxy's user header is refused with `401` and
  `WWW-Authenticate: Bearer`: they are credentials a person types or a browser sends by itself, not ones an assistant
  should hold. Writes are therefore safe from cross-site request forgery: a browser never adds the token by itself,
  and a request with only a session cookie is refused whatever its `Origin`. Only the `Authorization` header is passed
  on to the API, never a cookie. Sudo is refused: a request with a `Sudo`, `X-Gitea-Sudo` or `X-Forgejo-Sudo` header or a `sudo` query
  parameter gets `400`.

Examples:

```sh
claude mcp add --transport http gitdepo https://git.example.com/api/mcp --header "Authorization: Bearer $TOKEN"
```

```json
{
  "mcpServers": {
    "gitdepo": {
      "type": "http",
      "url": "https://git.example.com/api/mcp",
      "headers": { "Authorization": "Bearer ${GITDEPO_TOKEN}" }
    }
  }
}
```

## Permissions

Every tool answers through the native API (`/api/v1`) with the caller's own token, client address and request: the
API's authentication, token scopes, public-only and repository-limited tokens, repository and organization
permissions, units turned off, restricted users, organization 2FA requirements, the trash, the IP allowlist and the
rate limits all apply as they do to an API call. A tool never returns what the same token couldn't read from the API,
and never changes what it couldn't change there; a repository you can't see answers `404`, as a missing one does.
Read tools send only `GET`s; each write tool sends its write (`POST`, `PATCH` or `DELETE`) to the fixed API routes
named below, so branch protection, push rules, approvals, code owners (`CODEOWNERS` of the target branch), status
checks, quota and every other merge veto apply as to an API call. Each tool call counts against the API rate limit like
the API requests it makes.

**Tool discovery is filtered by the token's scopes.** A token sees only the tools whose scopes it holds (`read` or
`write` of a category both count); every call is still checked again by the API.

| Scopes | Tools |
| --- | --- |
| `read:organization` | `git_projects_list` |
| `read:repository` | `git_repos_list` (its `org` and `project_id` filters also need `read:organization`), `git_repo_get`, the content tools, `code_search`, `pr_list`, `pr_get`, `pr_diff`, `pr_changes`, `pr_commits`, `pr_merge_check`, `build_status_list` |
| `read:repository` and `read:issue` | `pr_activities`, `pr_comments_list` |
| `write:repository` | the write tools below and `rules_file_validate` |
| `read:repository` and `write:issue` | `pr_comment` |

OAuth2 tokens without scopes and Actions job tokens see every tool.

In read-only maintenance mode the read tools keep working and the write tools are refused with `503` and "the instance
is in read-only maintenance mode: writes are refused" (the API would refuse their writes too). In full maintenance mode
only site administrators can use the tools.

## Tools

The read tools are marked `readOnlyHint`, the write tools are not; only `git_branch_delete` is marked
`destructiveHint`. Repositories are named by their full name: `owner/repo`, or
`owner/project/repo` for a repository in a [project](projects.md). Results are JSON in `structuredContent`, with a text
copy for older clients. Lists take `page` (from 1) and `limit` (default 30, at most 100) and answer
`{"items": [...], "next_page": n}`, where `next_page` is `0` on the last page.

| Tool | Input | Answers with |
| --- | --- | --- |
| `git_projects_list` | `org` | `GET /orgs/{org}/projects` |
| `git_repos_list` | `query`, or `org`, or `org` and `project_id` | `GET /repos/search`, `/orgs/{org}/repos` or `/orgs/{org}/projects/{id}/repos` |
| `git_repo_get` | `repo` | `GET /repos/{repo}` |
| `git_branches_list` | `repo` | `GET /repos/{repo}/branches` |
| `git_tags_list` | `repo` | `GET /repos/{repo}/tags` |
| `git_commits_list` | `repo`, `ref`, `path` | `GET /repos/{repo}/commits` |
| `git_commit_get` | `repo`, `sha` | `GET /repos/{repo}/git/commits/{sha}` |
| `git_tree_list` | `repo`, `ref`, `path` | `GET /repos/{repo}/contents/{path}`: name, path, type, size and SHA of each entry |
| `git_file_read` | `repo`, `ref`, `path` | `GET /repos/{repo}/raw/{path}`: the text of a UTF-8 file up to 1 MiB; larger or binary files are refused |
| `git_compare` | `repo`, `base`, `head` | `GET /repos/{repo}/compare/{base}...{head}`: commits and changed files |
| `code_search` | `repo`, `query`, `branch`, `mode` | `GET /repos/{repo}/search/code` (needs the code indexer) |
| `pr_list` | `repo`, `state` | `GET /repos/{repo}/pulls` |
| `pr_get` | `repo`, `number` | `GET /repos/{repo}/pulls/{number}` |
| `pr_diff` | `repo`, `number` | `GET /repos/{repo}/pulls/{number}.diff`, cut at the last line before 1 MiB (`truncated: true`) |
| `pr_changes` | `repo`, `number` | `GET /repos/{repo}/pulls/{number}/files` |
| `pr_commits` | `repo`, `number` | `GET /repos/{repo}/pulls/{number}/commits` |
| `pr_activities` | `repo`, `number` | `GET /repos/{repo}/issues/{number}/timeline`, for a pull request only |
| `pr_comments_list` | `repo`, `number` | general comments, and the first 100 reviews with their inline comments |
| `pr_merge_check` | `repo`, `number` | `GET /repos/{repo}/pulls/{number}/merge-check`: whether it can be merged and every check that blocks it |
| `build_status_list` | `repo`, `ref` | `GET /repos/{repo}/commits/{ref}/status`: the combined state and each status |

| `pr_tasks_list` | `repo`, `number` | `GET /repos/{repo}/pulls/{number}/tasks` |
| `rules_file_validate` | `repo`, `content` or `ref` | `POST /repos/{repo}/rules-file/validate`: checks a draft of [`.gitdepo/rules.yaml`](rules-file.md), or the file a pull request into `ref` would follow; it only reads (it works in read-only maintenance mode), but as a POST of the API it needs `write:repository` |

### Write tools

| Tool | Input | Sends |
| --- | --- | --- |
| `git_branch_create` | `repo`, `name`, `from` | `POST /repos/{repo}/branches` |
| `git_branch_delete` | `repo`, `name` | `DELETE /repos/{repo}/branches/{name}` |
| `git_commit_create` | `repo`, `branch`, `new_branch`, `message`, `files` | `POST /repos/{repo}/contents`: one commit of 1 to 100 files (`create`, `update` with the current `sha`, `delete`; `content` as text or `content_base64`; paths relative to the repository root, without `..` segments) and at most 10 MiB of content; at most 4 commits at once per server process, beyond that `503` busy, retry; answers the commit and each file's path and blob SHA |
| `git_tag_create` | `repo`, `name`, `target`, `message` | `POST /repos/{repo}/tags` |
| `pr_create` | `repo`, `head`, `base`, `title`, `body` | `POST /repos/{repo}/pulls` |
| `pr_update` | `repo`, `number`, `title`, `body`, `base`, `state` | `PATCH /repos/{repo}/pulls/{number}` |
| `pr_comment` | `repo`, `number`, `body` | `POST /repos/{repo}/issues/{number}/comments`, for a pull request only |
| `pr_review` | `repo`, `number`, `event` (`approve`, `request_changes`, `comment`), `body`, `commit_id`, `comments` | `POST /repos/{repo}/pulls/{number}/reviews`; an approval needs `commit_id`, the head you reviewed |
| `pr_merge` | `repo`, `number`, `head_commit_id`, `method`, `title`, `message`, `delete_branch` | `POST /repos/{repo}/pulls/{number}/merge`, never with `force_merge`; `head_commit_id` (the head you checked) is required, so a push after the review is never merged unreviewed |
| `pr_task_create` | `repo`, `number`, `content`, `comment_id` | `POST /repos/{repo}/pulls/{number}/tasks` |
| `pr_task_resolve` | `repo`, `number`, `task_id` | `PATCH /repos/{repo}/pulls/{number}/tasks/{id}` with status `done` |
| `build_status_set` | `repo`, `sha`, `state`, `context`, `description`, `target_url` | `POST /repos/{repo}/statuses/{sha}` |

As in the API and on the web, commenting and adding tasks need only read access to the repository. A write that
succeeded but whose answer is longer than the limit answers `{"ok": true, "truncated": true}`, never an error, so it is
not sent again.

A renamed or moved repository is found under its old name by the read tools: they follow the API's redirect once, if
it points into the API. A write tool never follows a redirect; it answers that the repository was renamed or moved, and
`git_repo_get` names it. A refused or failed call is a tool error (`isError: true`) with the API's status and message, for example
`404 Not Found: The target couldn't be found.` An API answer above 8 MiB is refused: ask for fewer items.

## Audit log

Every tool call is recorded in the [audit log](audit-log.md) (category `activity`) with the credential used:

- `activity.mcp.tool`: the tool, the status and the repository or organization it read (`target`). The target is
  recorded only for a successful call; a refused one names the actor, never the repository asked for.
- `activity.mcp.tool.aggregated`: failed calls after the first of a minute, per client address, credential, tool and
  status, like failed API requests.

The API requests a tool makes are recorded as any API request is: every write as `activity.api.write` with the same
credential, reads only with `[audit] LOG_READS`, for a private repository.
