# Fine-grained token scopes

Access tokens (personal, organization, project and repository tokens) take two kinds of scopes:

- **Category scopes**, `read:<category>` and `write:<category>`, as before: `read:repository`, `write:issue`, `all`, ...
- **Fine-grained scopes**, `<resource>:<level>`, with the levels `read` < `write` < `manage`. A higher level includes
  the lower ones.

A token can never do more than its owner's permissions allow: the scopes only narrow it.

## Resources

| Resource        | Category     | Levels               | What it covers |
|-----------------|--------------|----------------------|----------------|
| `code`          | repository   | read, write, manage  | Contents, branches, tags, commits, git HTTP and LFS (clone, push). Write can rename a branch, and renaming the default branch changes the repository's default branch. Deleting a tag, also by git push, turns its release into a draft. Manage only adds reading branch and tag protection rules (see below). |
| `pull_request`  | repository   | read, write, manage  | Pull requests and reviews. Write can delete the token owner's own reviews. Manage covers merging (which may delete the head branch), the merge queue, dismissing reviews and, for a site admin, deleting other users' reviews. Merging also needs `code:write` (see below). |
| `commit_status` | repository   | read, write          | Commit statuses. |
| `wiki`          | repository   | read, write, manage  | Wiki pages through the API and the wiki git repository. |
| `actions_run`   | repository   | read, write, manage  | Actions runs, jobs, logs, artifacts and scheduled runs. Write can start a workflow by hand, now or later, on a branch or a tag only. Manage covers deleting runs and artifacts and keeping runs. |
| `issue`         | issue        | read, write, manage  | Issues and comments. Write can also delete comments, tracked times and attachments (of issues and comments), as far as the owner's permissions allow. Manage covers labels, milestones, deleting issues, pins and locks. |
| `package`       | package      | read, write, manage  | Packages (package registries and the API). Write can overwrite what is published where the registry allows it (conan, arch, helm, container tags, npm dist-tags). Manage covers deletes. |

Releases and their assets have no fine-grained scope, by design: reading them (the API and release downloads) needs
`read:repository`, and creating, editing, publishing or deleting them or their assets needs `write:repository`.

Two rules match GitHub's token permissions:

- **Merging writes code.** A merge writes the target branch, so merging a pull request, scheduling an auto merge and
  adding a pull request or a stack to the merge queue need `code:write` as well as `pull_request:manage`
  (`POST /pulls/{index}/merge`, `/merge-queue` and `/stack/merge-queue`). Cancelling an auto merge and leaving the
  merge queue write no code and need only `pull_request:manage`. `write:repository` holds both, so category tokens
  work as before. The web merge pages take no token at all.
- **Protection rules are repository settings.** Creating, editing or deleting a branch or tag protection rule needs
  `write:repository` and repository admin; `code:manage` alone is refused. Reading the rules stays with
  `code:manage` (and repository admin): a rule names users, teams and deploy keys, so `code:read` does not show it.
  Organization and project rules need the organization scope, as before.

## Compatibility

- A category scope holds every fine-grained scope of its category. `read:repository` holds `code:read`,
  `pull_request:read`, and so on, and `write:repository` holds every level of each of them. So existing tokens keep
  exactly what they had.
- A fine-grained scope never grants more than its category scope: `code:manage` is part of `write:repository`.
- Scopes are stored as text. Normalizing drops a fine-grained scope that a category scope or a higher level already
  holds (`code:read,read:repository` becomes `read:repository`). No migration is needed.
- `[security] ACCESS_TOKEN_ALLOWED_SCOPES` and `ACCESS_TOKEN_SCOPES_REQUIRING_REPO_RESTRICTION` accept fine-grained
  scopes:
  - A scope is allowed when a listed scope holds it.
  - A rule that requires restriction to specific repositories applies to every token holding any part of the rule
    above the rule's next lower level. For example, `code:write` falls under a `write:repository` rule, but `code:read`
    does not.
- Repository-limited tokens may hold the fine-grained scopes of the repository and issue categories. Package scopes,
  fine-grained or not, need an organization token covering every repository.
- Site admins keep the admin category scopes for automation.
- OAuth2 applications may request fine-grained scopes like any other API scope (`openid code:read`); a grant's
  tokens then hold just those. A grant that names API scopes (`resource:level`) none of which is valid, e.g. a
  misspelled `code:admin`, grants nothing; a grant of OpenID scopes only (`openid profile`) still grants every scope.
  An MCP authorization that names no API scope gets the MCP default scopes; one that names only invalid ones gets
  nothing.
- Scope names are exact: lower case, no spaces. `Code:Read` and ` code:read` are refused when a token is created.

## Where it is enforced

- **API (`/api/v1`):** every route keeps its category check (`tokenRequiresScopes`). The route table
  `routers/api/v1/permissions/fine_scopes.go` names the fine-grained scope a route accepts in its place:
  - The fine-grained scope is consulted only when the category check fails.
  - It counts only for its own category.
  - On a write method, it counts only at write level or above.
  - `TestFineScopeRoutesExist` checks that every entry still names a registered route, under each repository mount.
- **git HTTP:** needs `code:read` / `code:write`, and `wiki:read` / `wiki:write` for the wiki repository.
  - A push that creates the repository (push-to-create) needs `write:repository`, as creating one through the API does.
  - Settings push options (`-o repo.private=…`, `-o repo.template=…`) need `write:repository`.
  - An AGit pull request (`refs/for/…`) needs `pull_request:write`.
  - The pre-receive hook reads the token's scope from the credential the server recorded for the push. A push with
    another credential (password, session, SSH key, the server itself) has no token scope to check. A token the hook
    can't confirm as the pusher's holds no scope there, so it can't open an AGit pull request or change settings.
- **LFS:** needs `code:read` / `code:write`.
- **Package registries (`/api/packages`, `/v2`):** need `package:read` / `package:write`, and `package:manage` to
  delete (any DELETE). Three routes don't follow the method: cargo's unyank (PUT) needs manage like the yank,
  conan's package delete (`POST …/packages/delete`, which deletes every binary for an empty list) needs manage, and
  cancelling a container blob upload (DELETE) needs only write. The login tokens of the container registry and
  conan carry the scope of the token they were made with; a credential that holds no scope gets no login token.
- **Raw file and archive downloads with a token:** need `code:read`.

## Not yet covered

These remain follow-ups:

- More resources:
  - `repo_settings`, `actions_config` (secrets, variables, runners), `environment`, `project`;
  - `organization`, `user`, `notification`, `activitypub`;
  - and the `admin_*` resources.

  These need a wider scope bitmap: 40 of 64 bits are in use.
- The Bitbucket REST subset (`/rest`) and MCP still check category scopes only.
- API routes that still take only their category scope:
  - `GET /repos/search`, `GET /search/code`;
  - `/repos/{owner}/{repo}/forks` and `/mirror-sync`;
  - `/pulls/{index}/update` and `/pulls/{index}/revert` (they write branches, so they need `write:repository`);
  - the organization and instance Actions run lists (`/orgs/{org}/actions/runs`, `/admin/actions/runs`);
  - checks made in a handler with `HasScope` rather than through the route table, such as the `read:issue` check
    of secret scanning alerts found in issue and pull request text.
- The wiki's raw files take no token at all.
- Attachments of issues.
- Pull request comments made through the issue comment routes, which follow `issue:*`.
