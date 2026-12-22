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
| `POST /rest/api/1.0/projects` | Creates a project (`key`, optional `name` and `description`); `201`. The key must be `ORG~PROJECT`, naming the organization; `name`, if given, must be the part after `~` in any case. Needs an organization owner. |
| `GET {P}` | One project. |
| `PUT {P}` | Renames the project (`name`) or changes its `description`; `200`, or `201` when the key changed with the name. A `key` in the request must be the key the project has afterwards. |
| `DELETE {P}` | Deletes a project that holds no repositories; `204`, `409` otherwise. |
| `GET {P}/repos` | The repositories of the project you can see, by slug. |
| `POST {P}/repos` | Creates a repository in the project (`name`; optional `description`, `public`, `defaultBranch`; `scmId` must be `git`); `201`. Private unless `public` is true. The native create rules apply (`name` and `defaultBranch` at most 100 characters, `defaultBranch` a valid branch name, `description` at most 2048); a violation answers `400`. Needs the right to create repositories in the organization. |
| `GET /rest/api/1.0/repos` | Searches the repositories in projects you can see, by slug: `name` and `projectname` (case-insensitive substrings), `projectkey`, `visibility` (`public`, `private`), `archived` (`ACTIVE` by default, `ARCHIVED`, `ALL`), `state` (`AVAILABLE`, `INITIALISING`, `INITIALISATION_FAILED`) and `permission` (`REPO_READ`, `REPO_WRITE`, `REPO_ADMIN`). |
| `GET {R}` | One repository, with its `http` and `ssh` clone links. |
| `PUT {R}` | Changes `name`, `description`, `public` or `archived` through the native repository edit, and moves the repository to another project of its organization when `project.key` names one; `201`. Needs repository admin (a move: an organization owner). A move is checked before anything is changed: a missing target project answers `404`, a name already taken there or a repository being migrated or transferred `409`. |
| `DELETE {R}` | Deletes the repository (into the trash, if the instance keeps one); `202`. Needs the native API's right to delete it. |
| `GET`, `PUT`, `DELETE {P}/permissions/users` and `{P}/permissions/groups` | Lists, grants (`name`, repeatable, and `permission` `PROJECT_READ`, `PROJECT_WRITE` or `PROJECT_ADMIN`; `204`) and revokes (`name`; `204`) project permissions of users and user groups. `filter` narrows the list by name. Needs an organization owner. |
| `GET`, `PUT`, `DELETE {R}/permissions/users` and `{R}/permissions/groups` | The same for a repository (`REPO_READ`, `REPO_WRITE`, `REPO_ADMIN`). Needs repository admin; groups need an organization owner. |
| `GET {R}/branches` | The branches, by name; `orderBy=MODIFICATION` puts the newest commit first; `filterText` narrows them by name. |
| `POST {R}/branches` | Creates a branch (`name`, `startPoint`: a commit ID or ref, the default branch if left out); `200`. |
| `POST /rest/branch-utils/1.0/projects/{projectKey}/repos/{repositorySlug}/branches` | Creates a branch, as `POST {R}/branches`; `201`. |
| `DELETE /rest/branch-utils/1.0/projects/{projectKey}/repos/{repositorySlug}/branches` | Deletes a branch (`name`; `endPoint`, the commit it must still be at; `dryRun` checks without deleting); `204`. The default branch answers `400`, a protected branch `403`, a branch that moved past `endPoint` `409`. |
| `GET {R}/branches/default` | The default branch; `204` for an empty repository, `404` if the configured default branch doesn't exist. |
| `GET {R}/default-branch` | The configured default branch (`id`, `displayId`, `type`), which may not exist yet. |
| `PUT {R}/default-branch` and `PUT {R}/branches/default` | Sets the default branch (`id`, `refs/heads/<name>` or the name); `204`. The branch must exist, except in an empty repository; `404` otherwise. Needs repository admin. |
| `GET {R}/tags` | The tags, by name (or newest first with `orderBy=MODIFICATION`); `filterText` narrows them. `hash` is the tag object of an annotated tag and is left out for a lightweight one. |
| `GET {R}/tags/{name}` | One tag; the name may hold slashes. |
| `GET {R}/commits` | The commits reachable from `until` (the default branch by default) and not from `since`, newest first. `path` keeps the commits that change it; `merges` is `include` (default), `exclude` or `only`. |
| `GET {R}/commits/{commitId}` | One commit. |
| `GET {R}/compare/commits` | The commits reachable from `from` and not from `to` (the default branch by default), newest first; `path` and `merges` as for `commits`. |
| `GET {R}/browse[/{path}]` | At `at` (a commit or ref, the default branch by default): a directory's entries (`path`, `contentId`, `type` `FILE`/`DIRECTORY`/`SUBMODULE`, `size` of files), directories first, 500 by default; or a page of a file's `lines`, 5,000 lines by default and at most, each cut at 64 KiB. A binary file answers no lines and `binary: true`. `type=true` answers only `{"type": …}`, `size=true` only `{"size": …}`. |
| `GET {R}/files[/{path}]` | The paths of every file under the directory at `at`, relative to it. |
| `PUT {R}/browse/{path}` | Commits a file (multipart/form-data: `content`, as a file part or a plain field; `branch`; optional `message`, `sourceCommitId`, `sourceBranch`) and answers the new commit. `sourceCommitId` is the commit the edit started from and is required when the file exists: if the file changed since then, the answer is `409`. With a `sourceBranch` other than `branch`, `branch` is created from it (`409` if it exists). `content` is at most `[repository.upload] FILE_MAX_SIZE` (`413`). Needs write access to the branch. |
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
| `POST /rest/git/1.0/projects/{projectKey}/repos/{repositorySlug}/tags` | Creates a tag (`name`; `startPoint`, a commit ID or ref, the default branch if left out; `message` makes it an annotated tag) and answers it; `409` if it exists. Needs write access to the code. |
| `DELETE /rest/git/1.0/projects/{projectKey}/repos/{repositorySlug}/tags/{name}` | Deletes a tag; `204`. A tag of a release answers `409` (delete the release in gitdepo). Needs write access to the code. |
| `GET`, `POST {R}/webhooks` | Lists the repository's webhooks, oldest first, or creates one (`name`, `url`, `events`; optional `active`, `configuration.secret`, `credentials`); `201`. See [Webhooks](#webhooks). Needs repository admin. |
| `GET`, `PUT`, `DELETE {R}/webhooks/{webhookId}` | One webhook, changes it (only the fields the request holds; `events` replace the events) or deletes it; `204`. Needs repository admin. |
| `GET /rest/build-status/1.0/commits/{commitId}` | The latest build status of each key on the commit in every repository you can read (the first 100 of them by ID), newest first (`orderBy` `NEWEST`, `OLDEST` or `STATUS`), with `projectKey` and `repositorySlug` for repositories in a project. `commitId` must be a full commit ID. |
| `POST /rest/build-status/1.0/commits/{commitId}` | Stores a build status (`SUCCESSFUL`, `FAILED` or `INPROGRESS`, as the legacy API accepts) in the one repository you can write the code of whose **branch head** is the commit. `404` if there is none, `409` if there are several (a fork or a mirror with the same branch head: a status there could pass that repository's required checks); post to the repository endpoint then, as for any other commit. |
| `GET /rest/build-status/1.0/commits/stats/{commitId}` | The count of those build statuses per state. |
| `POST /rest/build-status/1.0/commits/stats` | The counts for up to 100 commits, keyed by commit ID. A read: `read:repository` is enough, and read-only maintenance allows it. |
| `GET`, `POST /rest/branch-permissions/2.0/projects/{projectKey}[/repos/{repositorySlug}]/restrictions` | The branch permissions of a project or repository, or creates one (an object) or several (an array of at most 100); `200`. `type`, `matcherType` and `matcherId` narrow the list. See [Branch rules](#branch-rules). |
| `GET`, `DELETE …/restrictions/{id}` | One branch permission, or removes it; `204`. |
| `GET /rest/default-reviewers/1.0/projects/{projectKey}[/repos/{repositorySlug}]/conditions` | The default reviewer conditions, as a list (not a page). |
| `POST …/condition`, `PUT`, `DELETE …/condition/{id}` | Creates (`200`), changes (`200`) or removes (`204`) a default reviewer condition. |
| `GET /rest/required-builds/latest/projects/{projectKey}/repos/{repositorySlug}/conditions` | The required builds conditions of a repository. |
| `POST …/condition`, `PUT`, `DELETE …/condition/{id}` | Creates (`200`), changes (`200`) or removes (`204`) a required builds condition. |
| `GET {R}/pull-requests` | The pull requests into the repository, newest first (100 at most per page): `state` `OPEN` (default), `DECLINED`, `MERGED` or `ALL`; `at` a branch, the target branch with `direction` `INCOMING` (default) or the source branch with `OUTGOING`; `order` `NEWEST` or `OLDEST`. See [Pull requests](#pull-requests). |
| `POST {R}/pull-requests` | Creates a pull request (`title`, `fromRef`; optional `description`, `toRef`, `reviewers`, `draft`); `201`. Without `toRef` the branching model's target, else the default branch. A pull request from that branch into that branch that is open already answers `409`. |
| `GET {R}/pull-requests/{id}` | One pull request. |
| `PUT {R}/pull-requests/{id}` | Changes `title`, `description`, `toRef` (the target branch), `draft` and `reviewers` (the list replaces the reviewers); `version` is required, and a pull request changed since that version answers `409` (`PullRequestOutOfDateException`, with `currentVersion`). Fields left out are unchanged. |
| `POST {R}/pull-requests/{id}/decline`, `…/reopen` | Declines (closes) an open pull request, or reopens a declined one; `version`, as a parameter or in the body, is checked when given. Any other state answers `409` (`IllegalPullRequestStateException`). |
| `GET {R}/pull-requests/{id}/participants` | The author, the reviewers and the other participants (those who commented). |
| `POST {R}/pull-requests/{id}/participants` | Adds a reviewer (`user`, `role` `REVIEWER`) and answers the participant. |
| `DELETE {R}/pull-requests/{id}/participants/{userSlug}` | Withdraws a reviewer's pending review request; `204`. |
| `PUT {R}/pull-requests/{id}/participants/{userSlug}` | Sets your own `status`: `APPROVED`, `NEEDS_WORK` or `UNAPPROVED`; `{userSlug}` must be you. |
| `POST`, `DELETE {R}/pull-requests/{id}/approve` | Approves, or withdraws your approval (`UNAPPROVED`). |
| `GET {R}/pull-requests/{id}/merge` | Whether you may merge the pull request with the target branch's default merge style: `canMerge`, `conflicted`, `outcome` (`CLEAN`, `CONFLICTED` or `UNKNOWN` while the check runs) and `vetoes`, one per native merge check that blocks it, plus a "Merge queue" veto when the target branch requires the merge queue. Needs a signed-in user and counts against the heavy rate-limit class. |
| `POST {R}/pull-requests/{id}/merge` | Merges through the native merge: `strategyId` (see [Merge strategies](#merge-strategies); the target branch's default style if left out), `message` (its first line is the title), `version` (as a parameter or in the body) checked when given. A merge the checks block answers `409` with `PullRequestMergeVetoedException` and the `vetoes`; a pull request that isn't open `409` with `IllegalPullRequestStateException`. Answers the merged pull request. |
| `GET {R}/pull-requests/{id}/activities` | What happened, newest first, ending with `OPENED`: comments (`COMMENTED`), reviews (`APPROVED`, `REVIEWED` for "needs work", `UNAPPROVED` for a dismissal), `DECLINED`, `REOPENED`, `MERGED`, `RESCOPED` (a push to the source branch) and `UPDATED` (title, target branch, review requests). |
| `POST {R}/pull-requests/{id}/comments` | Comments (`text`): on the pull request; on a line of its diff with `anchor` (`path`, `line`; `fileType` `FROM` or `lineType` `REMOVED` for the old side), where `path` must be a file the pull request changes and `line` a line of it on that side (else `400`); or as a reply to a comment on a line with `parent` (`id`). A new line comment while you have a pending review of the pull request answers `409`: finish or discard the review in gitdepo first. `201`. |
| `GET {R}/pull-requests/{id}/comments/{commentId}` | One comment. |
| `PUT {R}/pull-requests/{id}/comments/{commentId}` | Changes the `text`; `version` is required, and a comment changed since answers `409` (`CommentOutOfDateException`). |
| `DELETE {R}/pull-requests/{id}/comments/{commentId}` | Deletes a comment; `version`, if given, must be its current one (checked in the same statement as the delete). `204`. |
| `GET {R}/pull-requests/{id}/changes`, `…/diff`, `…/diff/{path}`, `…/commits` | The files, diff and commits of the pull request: its head (`refs/pull/<n>/head`, else, while it is open, its source branch) compared with the merge base, as on its Files changed tab; `404` (`NoSuchCommitException`) when neither exists. Same fields as the commit endpoints. |
| `GET /rest/api/1.0/users` | The users you can see, by name, as the native user search (`/api/v1/users/search`): limited users only to signed-in users, private users only to themselves and site administrators, and only public users to a token limited to public repositories. `filter` matches the name, the full name or, for a signed-in caller, an email address you may see. `permission` and `group` filters answer `400`. |
| `GET /rest/api/1.0/users/{userSlug}` | One user you can see, as the native user profile decides (a private user only to themselves and site administrators, a limited one only to signed-in users); your own slug answers yourself. `links.self` points at the profile. A user you can't see answers exactly like a missing one (`404`, `NoSuchUserException`). |
| `GET /rest/ssh/1.0/keys` | Your SSH keys, oldest first. With `user` (or `userName`) naming another user: that user's, for a site administrator. |
| `POST /rest/ssh/1.0/keys` | Adds an SSH key (`text`, optional `label` and `expiryDays`); `201`. The label defaults to the key's comment, or to its fingerprint when it has none or another of your keys has that label; `expiryDays` is at most 36,500. The native key checks apply: an invalid or already used key answers `422`, an expiry the instance's SSH key policy refuses `422`. With `user`: to another user, for a site administrator. |
| `GET`, `DELETE /rest/ssh/1.0/keys/{keyId}` | One of your SSH keys, or deletes it; `204`. Another user's key answers like a missing one, except to a site administrator. |
| `DELETE /rest/ssh/1.0/keys` | Deletes all your SSH keys (with `user`: that user's, for a site administrator); `204`. Keys a login source manages stay, as when you delete them one by one. |
| `GET /rest/api/1.0/admin/users` | Every user, by name, with `directoryName` (the login source, or `gitdepo internal directory`), `createdTimestamp` and `lastAuthenticationTimestamp`. `filter` matches the name, full name or email address. |
| `GET`, `POST`, `DELETE /rest/api/1.0/admin/groups` | Lists the user groups (Site administration → User groups) by name (`filter`), creates one (`name`, no roles; `409` when the name is taken) or deletes one (`name`) with its memberships and team links; the group is the answer. |
| `GET /rest/api/1.0/admin/groups/more-members`, `…/more-non-members` | The users who are (or are not) members of the group `context`, by name (`filter`). |
| `GET /rest/api/1.0/admin/users/more-members`, `…/more-non-members` | The groups the user `context` is (or is not) a member of, by name (`filter`). |
| `POST /rest/api/1.0/admin/groups/add-user`, `…/add-users`, `…/remove-user` and `/admin/users/add-group`, `…/add-groups`, `…/remove-group` | Adds users to groups or removes one, through the native user group service, so the group's team links and roles follow; `200`. Removing a user who is no member answers `404`. |

Every other path under `/rest/` answers `404` with `com.atlassian.bitbucket.NoSuchEntityException` and a message that
points at the gitdepo API (`/api/swagger`); so do `POST`, `PUT` and `DELETE /rest/api/1.0/admin/users` and the other
`/admin/users/...` paths that create, change, rename or erase users or set their passwords: use the native admin API.

`/rest/build-status/latest/...`, `/rest/branch-utils/latest/...`, `/rest/git/latest/...`, `/rest/ssh/latest/...`,
`/rest/default-reviewers/latest/...` and `/rest/required-builds/1.0/...` are the same as their `1.0` (or `latest`) paths,
and `/rest/branch-permissions/latest/...` as `2.0`.

## Writes

Every write goes through the native service the gitdepo API and web use, with their checks: branch creation and
deletion through the branch service, so branch protection (the [default branch
protection](default-branch-protection.md) included), the branching model and the pre-receive hook apply as for a push;
file edits through the files service the native contents API uses, so the same branch protection, protected files and
the pre-receive hook apply; tags through the release service, so protected tags refuse creating and deleting a tag
(`403`); webhooks through gitdepo's webhooks; project and repository changes through the project and repository
services, so names, organization policies, quotas, archived organizations and read-only maintenance refuse them as on
the native API.

Permissions map to gitdepo's own, as `admin bitbucket-import` maps them, so an import and later API calls agree:

| Bitbucket | gitdepo |
| --- | --- |
| A user's project permission | Membership of the team `<project>-read` or `<project>-write` (Code and pull requests at that access, linked to the project, so it covers every repository in it), created on the first grant |
| A group's project permission | A link of the user group of that name (Site administration → User groups) to that team |
| A user's repository permission | Collaborator of the repository at that access |
| A group's repository permission | A link of the user group to the team `<project>-<repo>-read` or `-write`, which holds only the repository |

`PROJECT_ADMIN` and `REPO_ADMIN` are granted as write, as the importer does: administering stays with organization
owners and repository admins. A grant replaces the user's or group's other grant on the same project or repository;
a membership through a user group is the group's grant and stays when a user's grant is revoked. The grant teams are
found by their shape and link, not their name, so they keep working after the project or repository is renamed or
moved; a new team whose name is taken by another team answers `409`. Where the instance adds team members by
invitation, a project grant sends one, and the user's other grant stays until it is accepted. A list shows exactly
what a revoke removes: direct members of the grant teams, collaborators, user groups linked to the grant teams, each
at the highest access. Inactive users can't be granted anything, but their grants can be revoked. Deleting a project
deletes its grant teams.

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

## Webhooks

A webhook is a gitdepo repository webhook (Settings → Webhooks), so it is delivered like any other: the payload is
**gitdepo's JSON payload** for the native event, not Bitbucket's, signed with the secret in `X-Hub-Signature-256`
(`sha256=<hex>`, Bitbucket uses `X-Hub-Signature`) and `X-Forgejo-Signature`; the instance's allowed host list
(`[webhook] ALLOWED_HOST_LIST`) applies. `credentials` are sent as Basic authorization. The secret and the
credentials are stored, never answered: `configuration` is always empty in an answer.

Events map to native events; an event gitdepo has none for answers `400`, as does an unknown event:

| Bitbucket | gitdepo |
| --- | --- |
| `repo:refs_changed` | push, branch or tag created, branch or tag deleted |
| `repo:forked` | fork |
| `pr:opened`, `pr:modified`, `pr:to_ref_updated`, `pr:merged`, `pr:declined` | pull request |
| `pr:from_ref_updated` | pull request synchronized |
| `pr:reviewer:updated` | pull request review requested |
| `pr:reviewer:approved`, `pr:reviewer:needs_work`, `pr:reviewer:changes_requested` | pull request reviewed |
| `pr:comment:added`, `pr:comment:edited`, `pr:comment:deleted` | pull request comment |
| `repo:modified`, `repo:comment:*`, `repo:secret_detected`, `mirror:repo_synchronized`, `pr:deleted`, `pr:reviewer:unapproved` | not supported (`400`) |

A native event delivers every Bitbucket event that maps to it, so `events` reads back all of them: a webhook created
with `pr:opened` lists the five pull request events. A webhook made in gitdepo lists the events it has a Bitbucket
key for; an update keeps its branch filter.

## Branch rules

Branch permissions, default reviewers and required builds are views of gitdepo's branch protection rules: a
repository's rules (Settings → Branches), or for a project the branch rules of the project. A write changes the rule of the branch or pattern it names, through the same checks, validation and audit log as
the native API, and creates the rule if there is none. Every endpoint needs repository admin, or an organization owner
for a project, and writes need a token with the `write:repository` (project: `write:organization`) scope.

A matcher is `BRANCH` (`refs/heads/<name>` or the name) or `PATTERN`, an Ant-style pattern that must start with
`refs/heads/` (Bitbucket matches other patterns against every ref, tags included). A pattern becomes a glob that matches
at least what Bitbucket's does (`release/**` becomes `release{,/**}`), and a rule is shown with the pattern it was made from. A rule made in gitdepo with a glob that isn't an
Ant pattern is shown as it is.

gitdepo applies only the **first** matching rule of a level to a branch (a branch name before patterns, then the older
rule), where Bitbucket applies every matching restriction. So a write never adds a rule that could share a branch
with another rule of the same level: a matcher that names an existing rule (`refs/heads/rc/**` names the rule
`rc{,/**}`) changes that rule, and any other matcher that could match a branch an existing rule matches answers `409`
naming that rule (for example a required build on `rel/1.0` while a restriction on `refs/heads/rel/*` exists). Use
the existing rule's matcher, or change the rules in gitdepo. For two patterns, gitdepo compares their fixed beginnings
and ends, so it can refuse patterns that never match the same branch.

| Bitbucket | gitdepo |
| --- | --- |
| `read-only` | Merges restricted to the exempted users and groups (merge allowlist) and pushes refused (to everyone else: the push allowlist) |
| `pull-request-only` | Pushes refused, or allowed only to the exempted users, groups and access keys (push allowlist) |
| `no-deletes` | Deleting the branch, allowed only to the exempted (delete allowlist) |
| `fast-forward-only` | Force pushes, allowed only to the exempted (force push allowlist) |
| Exempted users | Users, by slug (login) |
| Exempted groups | Teams of the organization (at repository level, teams with access to the repository) |
| Exempted access keys | Deploy keys with write access, by the `id` of their key (repository level only, not on `read-only`) |
| A default reviewer condition | An approval rule of the target branch's rule that requests reviews from its reviewers; `requiredApprovals` of them must approve. The source matcher limits the review requests to pull requests from matching branches. |
| A required builds condition | The rule's required status checks (`buildParentKeys`, matched literally) |

Every gitdepo branch rule refuses deleting the branch and force pushes, so a branch with any rule always shows a
`no-deletes` and a `fast-forward-only` restriction. Removing one of them answers `409` while the branch has other
restrictions or settings (remove those first); otherwise it removes the rule. Removing `read-only` lifts the push and
merge restrictions, `pull-request-only` the push restriction. A restriction's ID is the rule ID times 10 plus its type
(1 `read-only`, 2 `no-deletes`, 3 `fast-forward-only`, 4 `pull-request-only`); a default reviewer condition's ID is
the approval rule's, a required builds condition's the rule's. Moving a condition to another branch (`PUT` with another
target matcher) gives it a new ID.

The protection gitdepo puts on a new repository's default branch can only be weakened by those allowed to relax it
(see [Default branch protection](default-branch-protection.md)); anyone else gets `403` for a restriction that would let more people
push, delete or force-push there, or for removing it. Deleting `read-only` there lifts only the merge restriction for
them, so the branch is `pull-request-only` again.

These answer `400` because gitdepo has no equivalent: `ANY_REF`, `MODEL_BRANCH` and `MODEL_CATEGORY` matchers, patterns
outside `refs/heads/`, the `no-creates` restriction type, `reviewerGroups`, `exemptRefMatcher`, `requiredForPullRequest`
or `requiredForMergeQueue` set to `false`, and access keys on a project or on `read-only`. Reviewers and exempted users
must be active users with write access to the code (project: organization members); a default reviewer condition needs
at least one reviewer and at most as many required approvals as reviewers.

## Pull requests

A pull request's `id` is its number in the repository. Every change goes through the native service the gitdepo web
and API use, so notifications, webhooks, the target branch's rules, PR title rules and the audit log apply as there:
creating through the pull request service, changes through the native edit, reviewers through review requests, and
statuses through reviews.

| Bitbucket | gitdepo |
| --- | --- |
| `OPEN`, `DECLINED`, `MERGED` | Open, closed without merging, merged |
| `version` | The pull request's version, which moves on with every change of the title, description, target branch, reviewers or state |
| `draft` | A work-in-progress title prefix (`[repository.pull-request] WORK_IN_PROGRESS_PREFIXES`): `draft: true` adds the first prefix, `false` removes it |
| A reviewer | A user whose review was requested or who reviewed |
| `APPROVED` | An approving review |
| `NEEDS_WORK` | A review requesting changes, with the text "Needs work" |
| `UNAPPROVED` | No review yet, or the reviewer's reviews dismissed |
| A participant | A user who commented, other than the author and the reviewers |
| `locked` | The conversation is locked |
| `openTaskCount`, `resolvedTaskCount` | The pull request's open and done tasks |

Reading pull requests needs read access to the code and pull requests; changes need what the native API needs (the
author or write access to pull requests for the title, description, target branch and state; for reviewers the
native review request rules; anyone who may read them for their own review status and for comments, unless the
conversation is locked; the poster or write access to pull requests to change or delete a comment; the native merge
checks for a merge) and an access token with the `write:repository` scope.

### Merge strategies

A merge's `strategyId` maps to a merge style, which the target branch's rules must allow:

| `strategyId` | gitdepo merge style |
| --- | --- |
| `no-ff` | Merge (always a merge commit) |
| `ff-only` | Fast-forward only |
| `squash` | Squash |
| `rebase-no-ff` | Rebase, then a merge commit |
| `rebase-ff-only` | Rebase |
| `ff`, `squash-ff-only` | None: `400`, naming the strategy to use instead |

A merge veto's `summaryMessage` names the native check (for example "Work in progress", "Approvals", "Status
checks") and its `detailedMessage` is the reason the gitdepo merge box shows.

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
- A project key is `ORG~PROJECT` (or the imported one) and can't be chosen freely; creating a project with any other
  key answers `400`. A repository's slug is its name in lower case: a name gitdepo doesn't accept answers `400`
  instead of being turned into a slug.
- `PUT {R}` moves a repository only within its organization, and ignores `forkable` and `defaultBranch`;
  `DELETE {R}` deletes at once instead of scheduling the deletion.
- Permissions: admin grants are stored as write (see [Writes](#writes)); a project's default permission and the
  global permissions (`/admin/permissions`) are not supported.
- Branch creation ignores `message`, and a branch name is checked as the native API checks it (at most 100
  characters).
- A file edit takes multipart/form-data only (anything else answers `400`); the commit's author and committer are the
  token's user. A conflict is a file whose content changed since `sourceCommitId` (also on a branch
  created from `sourceBranch`).
- Setting the default branch of a non-empty repository needs an existing branch.
- Webhooks send gitdepo's payloads (see [Webhooks](#webhooks)); `sslVerificationRequired` reads back the
  instance's `[webhook] SKIP_TLS_VERIFY` and is ignored in a request, `statistics` and the `event` filter of the list
  are not supported.
- Repository search with `permission` checks each repository of the page, so a page can hold fewer than `limit`
  values (follow `nextPageStart`), and `limit` is at most 100 there; `name` and `projectname` match substrings.
- Branch rules: a branch has one `read-only` or `pull-request-only` restriction at most (creating
  `pull-request-only` on a `read-only` branch answers `409`), and a second restriction of a type replaces the
  exemptions of the first. `no-deletes` and `fast-forward-only` are always present (see [Branch rules](#branch-rules)).
  A bulk create is applied to the rules in order in memory and checked whole (conflicts, overlapping rules, the
  default branch protection) before anything is saved. Required builds exist only per
  repository, as in Bitbucket 10.2, and every condition is required for pull requests and the merge queue. A default
  reviewer's source matcher limits who is asked for a review, not the approvals required. A rule that lets every
  deploy key push shows no access keys.
- Pull requests: a `fromRef` or `toRef` in another repository (a fork) answers `400`; open them in gitdepo.
  `OUTGOING` lists the pull requests from the repository into itself. `filterText`, `role`, `participantStatus`,
  `withAttributes` and `withProperties` of the list are ignored, and `properties` holds no `mergeResult` for a closed
  pull request.
- `UNAPPROVED` dismisses your earlier reviews (the timeline shows the dismissal), and you then show as a participant
  until you review again. Removing a reviewer who already reviewed withdraws nothing: their review stays, and they
  stay a reviewer; a `PUT` list that leaves them out only withdraws pending requests. Group (team) review requests
  are not shown.
- Pull request comments: a reply is only possible to a comment on a line (gitdepo threads only those), a comment on a
  whole file (`anchor` without `line`) answers `400`, and a comment's `comments` (its replies) is always empty: replies
  show as comments of their own in `activities`. Comments have no `severity` (always `NORMAL`) and no tasks; `state` is
  `RESOLVED` for a resolved conversation. There is no `GET …/comments` list (use `activities`). Comments of a pending
  (unsubmitted) review are not shown to anyone.
- Pull request merges: `autoSubject` and `autoMerge` are ignored, and a target branch that requires a merge queue
  vetoes the merge (add the pull request to the queue in gitdepo). A request body that carries a `version` (merge,
  decline, reopen, comment delete) must be JSON: another content type answers `415`, so a version is never skipped. The diff, changes and commits endpoints ignore `sinceId` and
  `untilId`, and `withComments`. An activity's `id` is the gitdepo timeline entry; `OPENED` has `id` 0.
- A comment in the body of `decline` is ignored.
- Users: `type` is always `NORMAL` (only individuals are listed, never organizations or bots) and `avatarUrl` is left
  out. An email address shows only where the native API shows it: to signed-in callers, and for a user who keeps it
  private only to that user and site administrators. The users list doesn't filter by `permission` or `group`.
- SSH keys are user keys only (deploy keys are under branch rules' access keys); `warning` is never set, and an invalid
  or duplicate key answers `422` (the native code) instead of `400` or `409`. A label is at most 255 bytes.
- Groups are gitdepo's user groups: a group created here grants no role, and `deletable` is always `true`. A
  membership a login source synced can be removed here, as in the native admin API, and the next sync adds it again.
  Users are created, changed, renamed and deleted only through the native admin API or the web (those `/admin/users`
  endpoints answer `404`), and `/admin/permissions`, `/admin/users/captcha` and `/admin/users/erasure` are not served.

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

Users need `read:user`; SSH keys `read:user` or `write:user`, and another user's keys also `read:admin` or
`write:admin`; the `/admin/...` endpoints a site administrator and `read:admin` or `write:admin`.

Writes need the write scope of their category (`write:organization` for projects and their permissions,
`write:repository` for repositories, branches, files, tags, the default branch, webhooks, permissions in them and
build statuses; creating a repository and
repository group permissions need both) and an **access token** (or an Actions job token): a password, also as Basic, and reverse-proxy authentication
answer `401`, since a browser can send those by itself. Writes to a project, creating a repository, repository group
permissions and repository moves also refuse a token limited to public or specific repositories, as the native project endpoints do. Build status writes need write
access to the code (deleting one needs repository admin). They go through the native permission checks for each repository, so a
token limited to public or specific repositories, a job token (its own repository only) and archived organizations
behave as in the native API. Pull requests need read access to the code and to pull requests. Diffs, changes, compare, `files` and `POST …/commits/stats` count against the heavy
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
