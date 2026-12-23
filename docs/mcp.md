# MCP server

gitdepo serves the [Model Context Protocol](https://modelcontextprotocol.io) at `/api/mcp`, so AI assistants and
agents can read code and pull requests with the permissions of the user whose token they use
([#656](https://github.com/InfiniteDepo/gitdepo/issues/656)).

This first part has the read tools. Write tools, OAuth client registration through Client ID Metadata Documents and
rules file validation follow.

## Connecting

- **Transport:** streamable HTTP, stateless: every request is a `POST /api/mcp` on its own, so any instance behind a
  load balancer can answer it without sticky sessions. `GET` and `DELETE` answer `405`. Answers are
  `application/json`. Protocol versions are negotiated by the official Go SDK (`github.com/modelcontextprotocol/go-sdk`),
  from `2026-07-28` down to the older ones. Request bodies are capped at 4 MiB.
- **Authentication:** a bearer token in the `Authorization` header (`Bearer <token>` or `token <token>`):
  - a personal, organization, project or repository access token;
  - an OAuth2 access token of an OAuth2 application registered in gitdepo (user settings → Applications);
  - an authorized integration's token or an Actions job token (`GITEA_TOKEN`).

  A password, a session cookie or a reverse proxy's user header is refused with `401` and
  `WWW-Authenticate: Bearer`: they are credentials a person types or a browser sends by itself, not ones an assistant
  should hold. Sudo is refused: a request with a `Sudo`, `X-Gitea-Sudo` or `X-Forgejo-Sudo` header or a `sudo` query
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
rate limits all apply as they do to an API call. A tool never returns what the same token couldn't read from the API;
a repository you can't see answers `404`, as a missing one does. Each tool call counts against the API rate limit like
the API requests it makes.

**Tool discovery is filtered by the token's scopes.** A token sees only the tools whose scopes it holds (`read` or
`write` of a category both count); every call is still checked again by the API.

| Scopes | Tools |
| --- | --- |
| `read:organization` | `git_projects_list` |
| `read:repository` | `git_repos_list` (its `org` and `project_id` filters also need `read:organization`), `git_repo_get`, the content tools, `code_search`, `pr_list`, `pr_get`, `pr_diff`, `pr_changes`, `pr_commits`, `pr_merge_check`, `build_status_list` |
| `read:repository` and `read:issue` | `pr_activities`, `pr_comments_list` |

OAuth2 tokens without scopes and Actions job tokens see every tool.

In read-only maintenance mode the tools keep working; in full maintenance mode only site administrators can use them.

## Tools

All tools are read-only (`readOnlyHint`). Repositories are named by their full name: `owner/repo`, or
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

A renamed or moved repository is found under its old name: a tool follows the API's redirect once, if it points into
the API. A refused or failed call is a tool error (`isError: true`) with the API's status and message, for example
`404 Not Found: The target couldn't be found.` An API answer above 8 MiB is refused: ask for fewer items.

## Audit log

Every tool call is recorded in the [audit log](audit-log.md) (category `activity`) with the credential used:

- `activity.mcp.tool`: the tool, the status and the repository or organization it read (`target`). The target is
  recorded only for a successful call; a refused one names the actor, never the repository asked for.
- `activity.mcp.tool.aggregated`: failed calls after the first of a minute, per client address, credential, tool and
  status, like failed API requests.

The API reads a tool makes are recorded as API activity only as any API read is: with `[audit] LOG_READS`, for a
private repository.
