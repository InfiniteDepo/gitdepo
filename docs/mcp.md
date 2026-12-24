# MCP server

gitdepo serves the [Model Context Protocol](https://modelcontextprotocol.io) at `/api/mcp`, so AI assistants and
agents can read and change code and pull requests with the permissions of the user whose token they use
([#656](https://github.com/InfiniteDepo/gitdepo/issues/656)).


## Connecting

- **Transport:** streamable HTTP, stateless: every request is a `POST /api/mcp` on its own, so any instance behind a
  load balancer can answer it without sticky sessions. `GET` and `DELETE` answer `405`. Answers are
  `application/json`. Protocol versions are negotiated by the official Go SDK (`github.com/modelcontextprotocol/go-sdk`),
  from `2026-07-28` down to the older ones. Request bodies are capped at 16 MiB (a commit of 10 MiB sent as base64 fits).
- **Authentication:** a bearer token in the `Authorization` header (`Bearer <token>` or `token <token>`):
  - a personal, organization, project or repository access token (the usual choice for bots): it follows the
    token rules of the API, so an expired or revoked token gets `401`, and so does one that breaks the access token
    scope policy once `ACCESS_TOKEN_SCOPE_POLICY_ENFORCE_AFTER` has passed;
  - an OAuth2 access token issued for the MCP endpoint (see [OAuth](#oauth) below);
  - an authorized integration's token or an Actions job token (`GITEA_TOKEN`).

  A password, a session cookie or a reverse proxy's user header is refused with `401` and
  `WWW-Authenticate: Bearer`: they are credentials a person types or a browser sends by itself, not ones an assistant
  should hold. Writes are therefore safe from cross-site request forgery: a browser never adds the token by itself,
  and a request with only a session cookie is refused whatever its `Origin`. Only the `Authorization` header is passed
  on to the API, never a cookie. Sudo is refused: a request with a `Sudo`, `X-Gitea-Sudo` or `X-Forgejo-Sudo` header or a `sudo` query
  parameter gets `400`.

## OAuth

Interactive MCP clients (editors, desktop assistants) can sign the user in themselves, with gitdepo as the OAuth
authorization server, following the [MCP authorization specification](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization):

1. A request without a valid token gets `401` with
   `WWW-Authenticate: Bearer realm="…", resource_metadata="<ROOT_URL>.well-known/oauth-protected-resource/api/mcp", scope="read:repository read:issue read:organization"`.
2. The protected resource metadata ([RFC 9728](https://www.rfc-editor.org/rfc/rfc9728)) names the resource
   (`<ROOT_URL>api/mcp`) and gitdepo as its authorization server; the authorization server metadata
   ([RFC 8414](https://www.rfc-editor.org/rfc/rfc8414)) is at `/.well-known/oauth-authorization-server` and in
   `/.well-known/openid-configuration` (with a sub-path `ROOT_URL`, clients find it at the latter, below the sub-path).
3. The user signs in to gitdepo as usual (password, 2FA, OAuth2/OIDC, LDAP or SAML single sign-on) and approves the
   client on the consent page, which shows the scopes and where the client redirects to.
4. The client exchanges the code for tokens at `/login/oauth/access_token`.

The rules:

- **The client:** either an OAuth2 application registered in gitdepo (user, organization or site settings →
  Applications), named by its client ID, or a client named by the `https` URL of its
  [Client ID Metadata Document](https://datatracker.ietf.org/doc/draft-ietf-oauth-client-id-metadata-document/). There
  is no Dynamic Client Registration.
- **Audience-bound tokens:** an authorization with `resource=<ROOT_URL>api/mcp` ([RFC 8707](https://www.rfc-editor.org/rfc/rfc8707))
  gives tokens for MCP only: `/api/mcp` takes them, the API (`/api/v1`), git and every other endpoint refuse them.
  MCP takes no other OAuth2 token: one issued without the resource is for the API only and is refused at `/api/mcp`
  with `401`. A refreshed token keeps the resource; a token request naming another resource gets `invalid_target`.
  MCP tokens are taken from the `Authorization` header only, never from the query string. The resource is compared
  with scheme and host case-insensitively and the default port (`:443`, `:80`) left out. Token introspection
  (`/login/oauth/introspect`) reports it as `aud`.
- **One grant per resource:** an application's MCP access is a grant of its own, next to its API grant, so a user can
  authorize one application for both and refreshing one never ends the other. Each shows separately under
  Authorized OAuth2 applications, the MCP one marked "MCP".
- **PKCE:** an authorization for the MCP resource needs PKCE with `S256`; `plain` or none is refused with
  `invalid_request`.
- **Scopes:** an authorization for the MCP resource that names no API scope (none, or only `openid`,
  `offline_access` and the like) gets `read:repository read:issue read:organization` (the read tools), never every
  scope. A client that needs the write tools asks for `write:repository` (and
  `write:issue` for `pr_comment`) itself.
- **Issuer:** the authorization response for the MCP resource, success or error, carries `iss`
  ([RFC 9207](https://www.rfc-editor.org/rfc/rfc9207)); other authorizations answer as they always did, so the
  metadata doesn't advertise it.
- **Loopback redirects:** for an `http` redirect URI on `localhost`, `127.0.0.1` or `[::1]` the port is ignored
  ([RFC 8252](https://www.rfc-editor.org/rfc/rfc8252#section-7.3)), so a client may listen on any port.

Since this release, an OAuth2 token issued without `resource=<ROOT_URL>api/mcp` no longer works at `/api/mcp`: clients
that used an API token from an OAuth2 application there must authorize again for the MCP resource (most MCP clients
do it themselves after the `401`). Personal access tokens are unaffected.

### Client ID Metadata Documents

A client whose `client_id` is an `https` URL is described by the JSON document at that URL. The URL must have a path
other than `/`, and no user information, query, fragment or dot segments. These clients are off by default: a site administrator
turns them on with `[oauth2] ENABLE_CLIENT_ID_METADATA_DOCUMENTS = true`, and can limit them to some hosts with
`[oauth2] CLIENT_ID_METADATA_DOCUMENT_HOSTS` (a comma-separated list of host names and `*` patterns, e.g.
`claude.ai, *.example.com`; empty allows every public host). gitdepo fetches the document when a signed-in user
starts an authorization:

- with `GET` and `Accept: application/json`, over https only, without a proxy and without following redirects (only
  `200` counts), within 5 seconds, reading at most 5 KiB;
- only from public addresses: the address is checked when connecting, so a name that resolves to a loopback, private
  or link-local address is refused;
- a document that can be used is kept for 10 minutes and then fetched again; an error is never kept;
- at most 10 documents per user at once, then one more every 6 seconds, and at most 2 fetches of one user at the same
  time (per server); beyond that the authorization is refused with "too many client metadata documents";
- a client no user has authorized is removed a day after its document was last fetched, by the cron task
  `cleanup_oauth2_metadata_clients` (Site administration → Dashboard).

The document must have `client_id` equal to the URL (compared as written), 1 to 20 `redirect_uris` (`https`, or `http`
on a loopback address for a local listener; custom schemes are refused), no `client_secret` or
`client_secret_expires_at`, and allow the `none` token endpoint authentication method (`token_endpoint_auth_method`
absent or `none`, or `none` in `token_endpoint_auth_methods_supported`); `grant_types` and `response_types`, when
present, must include `authorization_code` and `code`. `client_name` is shown on the consent page as plain text,
with a notice that no one registered the client and where it describes itself; without a name the URL's host is
shown. A refused document shows the reason on gitdepo's error page, never as a redirect to the client.

Such a client is public (it has no secret: a token request with one gets `invalid_client`), its tokens are always
for the MCP resource, and it doesn't appear in any list of applications; users see and revoke its access under user
settings → Applications → Authorized OAuth2 applications. While `ENABLE_CLIENT_ID_METADATA_DOCUMENTS` is off,
authorizations and token requests of such clients are refused, and the metadata says
`client_id_metadata_document_supported: false`. `client_name` is shown without control, bidirectional and zero-width
characters.

## Examples

With OAuth, a client needs only the URL:

```sh
claude mcp add --transport http gitdepo https://git.example.com/api/mcp
```

With a token:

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
| `write:repository` | the write tools below, `rules_file_validate`, and `pr_tasks_list` with `read:repository` |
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

Every tool call is recorded in the [audit log](audit-log.md) (category `activity`) with the credential used: the
access token's ID, or for an OAuth2 token the grant's ID (`oauth2_grant`), which names the user and the client:

- `activity.mcp.tool`: the tool, the status and the repository or organization it read (`target`). The target is
  recorded only for a successful call; a refused one names the actor, never the repository asked for.
- `activity.mcp.tool.aggregated`: failed calls after the first of a minute, per client address, credential, tool and
  status, like failed API requests.

The API requests a tool makes are recorded as any API request is: every write as `activity.api.write` with the same
credential, reads only with `[audit] LOG_READS`, for a private repository.
