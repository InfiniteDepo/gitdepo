# Fine-grained token scopes

Access tokens (personal, organization, project and repository tokens) take two kinds of scopes:

- **Category scopes**, `read:<category>` and `write:<category>`, as before: `read:repository`, `write:issue`, `all`, ...
- **Fine-grained scopes**, `<resource>:<level>`, with the levels `read` < `write` < `manage`. A higher level includes
  the lower ones.

A token can never do more than its owner's permissions allow: the scopes only narrow it.

## Resources

| Resource        | Category     | Levels               | What it covers |
|-----------------|--------------|----------------------|----------------|
| `code`          | repository   | read, write, manage  | Contents, branches, tags, commits, git HTTP and LFS (clone, push). Manage covers branch and tag protection rules. |
| `pull_request`  | repository   | read, write, manage  | Pull requests and reviews. Manage covers merging, the merge queue and dismissing reviews. |
| `commit_status` | repository   | read, write          | Commit statuses. |
| `release`       | repository   | read, write, manage  | Releases and their assets. Manage covers deletes. |
| `wiki`          | repository   | read, write, manage  | Wiki pages through the API and the wiki git repository. |
| `actions_run`   | repository   | read, write, manage  | Actions runs, jobs, logs, artifacts and scheduled runs. Manage covers deleting runs and artifacts and keeping runs. |
| `issue`         | issue        | read, write, manage  | Issues and comments. Manage covers labels, milestones, deletes, pins and locks. |
| `package`       | package      | read, write, manage  | Packages (package registries and the API). Manage covers deletes. |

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

## Where it is enforced

- **API (`/api/v1`):** every route keeps its category check (`tokenRequiresScopes`). The route table
  `routers/api/v1/permissions/fine_scopes.go` names the fine-grained scope a route accepts in its place:
  - The fine-grained scope is consulted only when the category check fails.
  - It counts only for its own category.
  - On a write method, it counts only at write level or above.
  - `TestFineScopeRoutesExist` checks that every entry still names a registered route, under each repository mount.
- **git HTTP:** needs `code:read` / `code:write`, and `wiki:read` / `wiki:write` for the wiki repository.
- **LFS:** needs `code:read` / `code:write`.
- **Package registries (`/api/packages`):** need `package:read` / `package:write`, and `package:manage` to delete.
- **Raw file downloads with a token:** need `code:read`.

## Not yet covered

These remain follow-ups:

- More resources:
  - `repo_settings`, `actions_config` (secrets, variables, runners), `environment`, `project`;
  - `organization`, `user`, `notification`, `activitypub`;
  - and the `admin_*` resources.

  These need a wider scope bitmap: 43 of 64 bits are in use.
- The Bitbucket REST subset (`/rest`) and MCP still check category scopes only.
- Web routes that accept tokens, apart from raw downloads (`code:read`).
- Attachments of issues and releases.
- Pull request comments made through the issue comment routes, which follow `issue:*`.
- Pull request revert and update-branch, which still need `write:repository`.
