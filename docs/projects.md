# URLs of repositories in projects

A repository in a project has three path segments, `org/project/repo`, where a repository outside a project has two, `org/repo`. This page lists the forms for the web, git, LFS, the API and redirects, and what to update in tools that build repository URLs from `owner/repo`. The examples use `gitdepo.example.com`, the organization `acme`, the project `payments` and the repository `ledger`.

A project has one level: a project holds repositories, and projects don't nest.

## Names

- Project and repository names may use letters, digits, `-`, `_` and `.`.
- `.`, `..`, `-` and names ending in `.git`, `.wiki`, `.rss` or `.atom` are reserved.
- A project and a repository directly under the organization can't share a name.
- Avoid repository names that equal a page name (`issues`, `raw`, `releases`). To address such a repository without doubt, use the ID forms below.

## Web

| What | URL |
|---|---|
| Repository | `https://gitdepo.example.com/acme/payments/ledger` |
| A page | `https://gitdepo.example.com/acme/payments/ledger/issues` |
| The same page with the separator | `https://gitdepo.example.com/acme/payments/ledger/-/issues` |
| The project | `https://gitdepo.example.com/acme/payments` |
| Project settings | `https://gitdepo.example.com/acme/payments/-/settings` |

- The `/-/` separator is optional for pages: both page forms above work, for repositories in projects and for those outside.
- Raw files, archives, release downloads and attachments also work at `…/ledger/-/raw/…` style paths. Use these when a token must authenticate the download.
- A repository you can't see answers like one that doesn't exist (404).
- Don't build URLs with `@<id>` segments; they are internal and refused.

## Git over HTTP and SSH, and LFS

| What | URL |
|---|---|
| Clone over HTTPS | `https://gitdepo.example.com/acme/payments/ledger.git` |
| Clone over SSH, port 22 | `git@gitdepo.example.com:acme/payments/ledger.git` |
| Clone over SSH, other port | `ssh://git@gitdepo.example.com:2222/acme/payments/ledger.git` |
| Wiki | the repository URL with `.wiki` before `.git` |
| LFS | the HTTPS clone URL is enough; the LFS endpoint is `…/ledger.git/info/lfs` |
| Go modules | `…/ledger?go-get=1` answers for `gitdepo.example.com/acme/payments/ledger` |

- There is no `/-/` form for git. Use the `.git` URL the repository page shows.
- LFS takes access tokens as the password of HTTP Basic authentication.
- Pushing to a repository that doesn't exist doesn't create it in a project.
- `go-get` names the full project path only to a viewer who can see the repository; anyone else gets the answer for `acme/payments` only.

## API

Every repository endpoint exists in three forms:

| Form | Example |
|---|---|
| Owner and name (repositories outside a project) | `/api/v1/repos/acme/ledger/issues` |
| Project form | `/api/v1/repos/acme/payments/ledger/-/issues` |
| ID | `/api/v1/repositories/42/issues` |

- The project form needs `/-/` between the repository and the rest of the path.
- The ID form works for every repository and doesn't change when the repository is renamed or moved. Store it in integrations that must outlive a move.
- A project or ID that doesn't exist, or that the token can't see, answers a plain 404.
- A repository in a project reports `full_name` as `acme/payments/ledger`, and a `project` object with `id`, `name`, `full_name` and `html_url`. `url`, `html_url`, `clone_url` and `ssh_url` already contain the project path. `url` ends in `/-`.
- `/api/v1/orgs/acme/projects` manages projects; each project also has `branch_protections`, `hooks`, `actions/secrets` and `actions/variables` endpoints.
- Endpoints that take a repository in the body (migration, token repository selection) accept a `project` name next to the repository name; it needs a token for the whole organization.

## Redirects

When a repository is renamed, moved into, out of or between projects, or a project is renamed, the old path keeps working as a redirect:

- Web pages answer 301 to the new path and keep the rest of the path and the query. Only `GET` and `HEAD` are redirected.
- git over HTTP answers 301 too. git doesn't follow a 301 after it was asked for credentials, so cloning a private repository from its old URL fails; update the remote with `git remote set-url origin <new url>`.
- SSH doesn't follow redirects; run `git remote set-url`.
- In the API only the old owner/name form redirects (to the project form). The project form and the ID form don't: after a rename, the old project-form URL answers 404.
- A redirect is followed only for someone who may see the new location.
- The old name stays taken in the organization until an owner removes the redirect at *Organization settings → Redirects*.

## Moving a project to another organization

A site administrator can move a project, with everything it owns, to another organization: in the project's settings (*Move to another organization*, which first shows what changes) or with `POST /api/v1/orgs/{org}/projects/{id}/transfer` (`{"new_org": "...", "dry_run": true}` lists what would change; `{"new_org": "...", "confirm": true}` moves it). There is no acceptance step, and the destination must be an organization. Neither organization may be archived.

- **Moves with the project:** its repositories (trashed ones included), branch rules, webhooks, Actions secrets and variables, and deploy keys. The project keeps its ID and name; its old path, and the old paths of its repositories, redirect to the new organization as for a rename.
- **Changes:** project branch rules lose the old organization's teams, users who aren't members of the new organization, and access token identities from their allow-lists. The repositories' own branch rules, their approval rules and their tag rules lose the old organization's teams, as in a repository transfer. That only makes a rule stricter. An approval rule (of the project or of a repository) that would be left without approvers refuses the move until it names a member or team of the new organization.
- **Removed:** the links of the old organization's teams to the project (and what they granted), the project's access tokens (revoked, each recorded in the audit log), the repositories' own access tokens, and collaborators who are members of the new organization, as for a repository transfer.
- **Stops applying:** what the old organization defines for all its repositories: its teams, branch rules, deploy keys, environments, secrets, variables and access tokens.
- **Refused while:** the new organization holds the project's name (a repository, a project, a redirect or a directory), is over its quota for repositories, or a repository of the project is being transferred, migrated or moved to other storage.

Everything in the database changes in one transaction. A project in the legacy storage layout has its directory renamed to follow the new organization's name; on any other layout the data stays where it is, unless the storage provider places shares by organization: then each repository is copied to the project's new share in the background, a few at a time, and the preview lists them (see [storage layout](storage-layout.md)). The names are read again under the project's lock, so a project or organization renamed after the preview moves under its current name. The move is recorded as `org.project.transferred` in both organizations, and each repository as `repo.repository.transferred`.

## Coming from Bitbucket Data Center or GitLab

`admin bitbucket-import --server <url> --org <org> --doer <admin>` imports the projects and repositories of a Bitbucket Data Center server into an organization (token from `--token-file` or `BITBUCKET_TOKEN`; `--dry-run` shows the plan, `--skip-unmapped`, `--key-expiry`, `--csv`, `--report-dir`, `--archive-source` and `--import-users` are described by `--help`; a stopped run resumes when run again, see [Resuming, run reports and cutover](#resuming-run-reports-and-cutover)). Each imported repository:

- shows **Migrated from Bitbucket** and the old `KEY/slug` in its header, linked to the old browse page when the server URL is plain http(s);
- shows a banner on its home page, "This repository moved here from Bitbucket", with a `git remote set-url origin <url>` command for each enabled clone protocol and a copy button. Dismissing it is remembered in that browser for 90 days;
- is found by repository search for `KEY/slug` or the old clone or browse URL.

The token is sent as a bearer token, also for git, so the import works with Bitbucket 10's default of Basic authentication turned off. A pull mirror (or a migration with LFS) from the migration form stores the token in its remote and sends it by Basic authentication at every sync, so a Bitbucket 10 server must allow Basic authentication with tokens for git; `--username` of `admin bitbucket-import` is ignored and only kept so older scripts still run. A REST call that Bitbucket answers with `429` (its rate limit) or `503` is sent again after the `Retry-After` it gives (at most 5 minutes), or after a backoff doubling from 1 second, up to 8 times. A run sends at most 10 REST requests per second (a retry counts as one), or as many as `--requests-per-second` gives (more than 0). Merges, declines and reopens are entries on the pull request's timeline, by the Bitbucket user who did them. Pull requests keep their reviewers' current state: an approval, "needs work" as a change request (both with the commit the reviewer last reviewed, when the clone has it), and a reviewer who hasn't acted yet as a review request (open pull requests only). Inline comments Bitbucket shows as outdated are imported as outdated; tasks (Bitbucket's blocker comments, on a pull request or a line) are imported as their comment and a task made from it, open or done as in Bitbucket and assigned to the pull request's author, so "all tasks resolved" blocks the same merges; the report lists each pull request with outdated comments, or with open tasks on inline comments that couldn't be placed because the pull request has no merge base or head commit (`partial`).

A branch permission on a repository's branching model (its development or production branch, or a branch type such as `HOTFIX`) becomes a rule on the branch, or the prefix (`hotfix/**`), the model names when the run reads it; it is reported `partial`, as a later change of the model doesn't move the rule. On a project, or for a branch or branch type the model doesn't have, it stays `unmapped`, as do other matchers gitdepo has no rule for (any ref, tags).

Pull request settings become parts of the branch rules of the same level (repository or project) and of the repository's settings:

- **Default reviewers:** an approval rule "Default reviewers" (then "Default reviewers 2", …) on the rule of the target branch, which asks the reviewers for a review and needs the condition's number of approvals; a source branch matcher limits who is asked, but the approvals are then required of pull requests from any branch. Reviewers are matched like other users and must be able to write the repository (members of the organization for a project rule); reviewer groups and unmatched reviewers are dropped and listed (`partial`), and a condition left with fewer reviewers than its required approvals, or none, is not imported (`skipped`, `unmapped`).
- **Required builds:** required status checks of the rule of the branch, one per build key (the commit status context is the key); exempt branches are not imported, so the builds are required of every pull request into the branch.
- **Merge checks** of a repository: minimum approvals, "no needs work" (block on rejected reviews) and "all tasks resolved" (block on incomplete tasks) go onto every rule of the repository and the rule of its default branch, so pull requests into other branches have none; "all reviewers approve" becomes "block on official review requests", which a comment review also answers (`partial`); a number of successful builds has no equivalent and is listed.
- **Merge strategies** of a repository, its own or its project's: the merge styles in [the strategy mapping](features.md) (`ff` and `squash-ff-only` are listed, and an unmapped default falls back to the first mapped style); gitdepo keeps merge styles per repository, so a project's configuration goes to each repository that uses it.
- **DevSensei:** a `devsensei.yaml` at the root of the default branch is converted into `.gitdepo/rules.yaml` and proposed in a pull request from `gitdepo/devsensei-rules` into the default branch (never committed on it, since the branch restrictions are imported later); a repository with a rules file keeps it, and an open pull request of an earlier run is left alone. The report has an item `rules_file` per repository, and an item `devsensei` for every part the conversion couldn't map exactly ([Converting a devsensei.yaml](rules-file.md#converting-a-devsenseiyaml)).
- **Build statuses** of every branch head and of the head of every open pull request become commit statuses of a new repository; Bitbucket lists them by commit only, so a fork's statuses of the same commit come along, links that aren't http(s) are dropped and user info is removed from the others. A status of a commit the repository doesn't have is left out and counted.

gitdepo applies only the first matching rule of a level to a branch, while Bitbucket applies every matching condition. So a condition goes onto a rule only if no other rule of the level could match the same branch; otherwise it is reported as `unmapped` with the rule it would overlap, never put on a rule that would switch another one off. An import only ever raises an existing rule of the same name (such as the default branch protection a new repository gets, a rule of an earlier import or one a user made), never lowers it, so it needs no permission to relax the default branch protection (where Bitbucket would allow more than an opened protection, its push, delete and force push settings stay and the rule is reported `partial`; the narrowing is checked again on the rule as stored when it is saved, so a change made meanwhile is never undone): pushes, merges, deletes and force pushes it allows only to some stay allowed only to those Bitbucket allows too, an allowlist Bitbucket sets is added where the rule has none, conditions are added (its approval rules and status checks stay, its required approvals are never lowered), a rule that requires every status check keeps requiring every one, approval rules already there are written exactly as stored, and settings Bitbucket has no word for (signed commits, stale approvals, the merge queue, merge styles, protected files, team allowlists, ...) stay as they are. Where Bitbucket allows more than the rule, the rule is reported as `partial` with "kept gitdepo's stricter setting". A rule has room for 20 approval rules; further default reviewer conditions, or conditions an existing rule's approval rules can't take, are reported as unmapped. A new rule that another rule of the level could shadow or be shadowed by (a plain name and a pattern both matching a branch: gitdepo applies plain names first) is not created: it is reported as unmapped, naming that rule, and blocks the run unless `--skip-unmapped` is passed; the default branch protection is left aside, as every new repository has one on its default branch. A new pattern rule that also matches the default branch is reported `partial`: the default branch protection, a plain name, applies there first. A branch rule made only for a condition, where none exists, also blocks deleting and force-pushing the branch, as every gitdepo rule does; the report says so. A second run reuses rules, approval rules and merge styles that already hold what it would import; merge styles that differ from Bitbucket's are kept as they are. `tests/bitbucket` seeds a Bitbucket 10.2 test instance and imports it; the `Bitbucket import` workflow runs it on pull requests that touch the importer and every night, and uploads the report.

### Users, groups, keys and forks

Permissions go to gitdepo users and user groups. By default an import only uses what already exists: a Bitbucket user matches the gitdepo user of the same login whose activated email address is the Bitbucket one, and a Bitbucket group the user group of exactly that name; everyone else is reported `skipped` with a reason code (`no_user`, `email_mismatch`, `email_not_activated`, `inactive`, `bb_inactive`, `no user group`).

`--import-users` also brings the people, through Bitbucket's admin API. It needs a site administrator as `--doer` and a token with Bitbucket admin rights; a Bitbucket personal access token can't call the admin API, so use OAuth 2.0 with the `SYSTEM_ADMIN` scope. Without admin rights the run reports "users, groups and SSH keys" as `skipped` and goes on as without the flag. Where Bitbucket refuses only part of the admin API (a personal token of an administrator can list the users of Bitbucket 10.2 but not read their SSH keys), only that part is `skipped`: user SSH keys, or the members of a group. It covers the users who hold a permission on the imported projects and repositories, the members of the groups that hold one, and the authors, reviewers and participants of the imported pull requests:

- **Users** match by email address first (an activated address of an active user allowed to sign in, whatever the login), and by login only when Bitbucket has no address for the user; a login that belongs to someone with other addresses is never taken over (`name_taken`). A user without a match is created as a **disabled placeholder** with the Bitbucket login, address and display name, no password and sign-in prohibited: nobody can sign in as it until an admin activates it (and the person sets a password or signs in through SSO), or merges it into the person's existing account with `admin bitbucket-merge-user --placeholder <login> --into <user>`. The account must be an ordinary one: not a site administrator and not restricted. The merge gives that account the authorship of the pull requests, comments, reviews, timeline entries, tasks, reactions (a reaction it already has is kept once) and releases the placeholder stands for in the repositories imported from that server, maps the Bitbucket user to it for later imports as an existing user (they never add Bitbucket SSH keys to it), and is recorded in the audit log (`account.user.placeholder_merged`); the placeholder stays disabled for an admin to delete. Bitbucket doesn't verify addresses, so the address stays unactivated: it passes no verified-domain rule and links no SSO account by address until the user confirms it. An existing user's details are never changed. Service accounts, inactive Bitbucket users, users without an address, users whose address another Bitbucket user also has (`email_shared`) and logins still held for a renamed user are `skipped`.
- **User groups:** a Bitbucket group that holds an imported permission maps to the user group of the same name (as Bitbucket's REST API does, see below), created if there is none and the name is usable, and gets its Bitbucket members who matched or were created. A user group that gives its members a site role (site or organization administrator, auditor, organization creation) or is linked to teams of another organization gets no members from an import.
- **SSH keys** of the users an import creates are added through the usual key checks, with the earliest of the Bitbucket expiry, the SSH key policy's maximum and `--key-expiry`. A key that another user or a deploy key already holds is `skipped`. The keys of an existing user are listed as `skipped` and never added: a match by an unverified Bitbucket address doesn't prove whose keys they are.

Branch permissions and default reviewers name only users that existed when the run started: a user the run creates is listed as dropped there, and as an import never widens a rule it wrote, add them to the rule by hand if they need it. Repository and project access keys become deploy keys (read-only or read-write as in Bitbucket) with or without the flag. Project and repository HTTP access tokens are listed as `unmapped`: tokens and secrets are never copied.

A repository forked in Bitbucket from another imported repository (in this run or an earlier one) becomes a fork of it in gitdepo (`fork`), unless the organization already has a fork of it or the fork is public and its origin private. The head of a pull request from a fork is never fetched from the fork: Bitbucket keeps it in the target repository as `refs/pull-requests/<id>/from`, which the import's clone brings, so the pull request keeps its commits even when the fork isn't imported or no longer exists, and no branch of the fork is added.

A second run recognises the users an import created by the record it keeps of them (Bitbucket server and user ID, removed with the user), never by name or address, and keeps their keys in step. It also reuses the groups, memberships, keys and fork links, so nothing is added twice.

### Resuming, run reports and cutover

An import can be stopped at any point (Ctrl-C, a dropped connection, a crash) and run again with the same flags; there is no separate resume flag:

- **Projects and repositories that are done** are `reused`: a repository is done once its origin is recorded, which is its import's last step.
- **A repository that is partly imported** is `resumed` where it stopped. gitdepo keeps a cursor per Bitbucket repository (`bitbucket_import_cursor`) with its phase: the git data, then the pull requests, then the build statuses. Pull requests are read oldest first and the cursor moves after each batch only once the batch, its comments and its reviews are stored, so a resumed run deletes the pull requests of a batch that was stored only in part and imports them again: nothing is duplicated, and pull request numbers stay Bitbucket's. Build statuses already copied are not copied twice. The report's notes on pull requests (outdated comments) list only the pull requests the run itself imported, not those stored by an earlier run. Each page of pull requests overlaps the previous one by half, so a pull request deleted in Bitbucket during the import doesn't make the next one skipped. A repository that fails before its git data is in is deleted and started over by the next run. A repository that is still partly imported can't be used until a run completes it; to give up on it, delete it.
- **Permissions, keys, branch rules and hooks** are planned again on every run against what is in gitdepo then, so the ones a stopped run didn't write are written and the others are `reused`. A failed repository's own ones wait for the run that completes it.
- **Branches and tags of a repository that is done** are refreshed first on every run, so a pull request merged in Bitbucket finds its merge commit. The import records, per branch and tag, the Bitbucket tip gitdepo's ref was last in step with (from the clone on). New branches and tags are added and a branch Bitbucket moved forward follows it (a `refs` item `updated` counts them); only a tip the fetch brought that equals the one Bitbucket listed is applied. A branch where gitdepo is ahead of Bitbucket is left alone. A branch Bitbucket rewrote (its new tip doesn't contain gitdepo's) follows Bitbucket only when no branch protection rule matches it and gitdepo's tip is still the recorded one, and the `refs` item names it; otherwise gitdepo's tip is kept and listed as `partial`, so commits made in gitdepo are never dropped. A tag Bitbucket moved, a branch or tag deleted in Bitbucket and one deleted in gitdepo are kept and listed as `partial` once, again only when they change (a protected branch also when its rule is removed); one deleted on both sides is not listed; a branch or tag created in gitdepo is never Bitbucket's. When neither tip of a ref changed (also when gitdepo is ahead), nothing is fetched. The refs are written directly, without git hooks: no branch rule is checked beyond fast-forward and no status check is required, as for a pull mirror. Like a mirror sync, the moved refs then send their push events by the repository owner (webhooks, and workflows triggered by a push) and the pull requests from and into a moved branch are checked again, which moves the heads of pull requests from it and adds their push comment. A run that failed after the refs moved leaves the branch and release rows and the push events to the next run. The `--requests-per-second` limit covers REST requests only, not git traffic (the listing and the fetches). Branches or tags whose names differ only in case aren't supported, as for branches in gitdepo.
- **Pull requests of a repository that is done** are read again when they changed: each run lists the repository's pull requests and reads, oldest change first, those whose Bitbucket `updatedDate` is at or after the repository's delta cursor (`bitbucket_origin.pull_updated`: the server's time, less a minute, when the last complete run listed them, taken from the `Date` of Bitbucket's answer, so a pull request changed while a run reads the list is read again by the next one; a pull request read again unchanged writes nothing). They are updated in place, keyed by their Bitbucket IDs (`bitbucket_imported`): title, description, state (merged, declined, reopened), head commit, comments (new, edited, deleted), tasks (state changes, a comment turned into a task or back) and reviewer states (an approval, "needs work", a reviewer who withdrew their verdict, whose earlier review is dismissed), and new pull requests are imported with their number. The heads of open pull requests are fetched under `refs/bitbucket-delta/` for the run only. Nothing a user changed in gitdepo is overwritten: a pull request, comment or reviewer state changed (or deleted) in gitdepo since the import keeps gitdepo's version, and the pull request is listed as `partial` with what wasn't applied; a new Bitbucket pull request whose number gitdepo already uses isn't imported and is listed the same way, and so is a pull request deleted in Bitbucket (once; gitdepo keeps it). A pull request imported by a version without delta re-imports is recorded as it is on its first such run, without any change (the `pull_requests` item says how many); later changes in Bitbucket update it, except edits and deletions of its earlier comments, which are listed as `partial`. The repository item stays `reused`, and a `pull_requests` item `updated` counts the pull requests changed and added. A run in which nothing changed in Bitbucket moves only the cursor.

Every run (dry runs too) writes a JSON report to `--report-dir` (the current directory by default): `bitbucket-import-<org>-<UTC time>.json`, a new file each time, never replacing one. It holds the options, every item with its status (`created`, `reused`, `resumed`, `updated`, `partial`, `skipped` for what isn't mapped, `failed`, `conflict`) and reason, the counts of the run (`summary`), and the counts over every run from the same server into the same organization whose report is in that directory (`totals`, the latest status of each item; dry runs left out). The command prints both counts after the items. A run the server refused (permissions, maintenance mode, another import running) still writes a report, with the error.

`--archive-source` archives each Bitbucket repository, which makes it read-only there, once it is imported whole: the repository is `created` or `reused` and nothing of it or its project `failed`. It is the only write the importer makes in Bitbucket (`PUT /rest/api/1.0/projects/<key>/repos/<slug>` with `"archived": true`, Bitbucket 8.0 and later, 10.2 included); nothing in Bitbucket is ever deleted. It needs admin rights on the repository, and Bitbucket refuses to archive a repository with open pull requests: a refusal, or any other error, is reported as `skipped` with Bitbucket's reason and never fails the run. A dry run lists the repositories it would archive, and one already archived is `reused`. For a cutover: import, check the report, run again with `--archive-source`, then move the clone URLs (below).

Run the command from the banner in each existing clone, or keep the old URLs working:

### Keeping Bitbucket's clone URLs

When the Bitbucket host name points at gitdepo, existing remotes, CI jobs and `known_hosts` entries keep working:

- **HTTPS:** `https://<host>/scm/<KEY>/<slug>.git` reaches the imported repository (git and LFS; the project key in any case). It needs no setting. The name `scm` is reserved for it. A repository the requester can't see answers like a missing one, and a push never creates a repository there.
- **SSH:** turn on the Bitbucket listener of the built-in SSH server in `[ssh.bitbucket]` (`ENABLED = true`, port `7999` by default). There, `ssh://git@<host>:7999/<key>/<slug>.git` reaches the imported repository; gitdepo paths stay on the normal SSH port. The listener works with the built-in SSH server only, not with OpenSSH.
- **Host keys:** copy Bitbucket's private host keys (`$BITBUCKET_HOME/shared/config/ssh-server-keys.pem`) and import them with `admin bitbucket-host-keys --file ssh-server-keys.pem`. They are written to `[ssh.bitbucket] HOST_KEYS_PATH` under the data path, which every pod of an installation with several pods shares (see [#651](https://github.com/InfiniteDepo/gitdepo/issues/651)), and the listener serves them after a restart. The command prints the `known_hosts` lines of the keys and records the import in the audit log; `--replace` replaces keys imported before.
- **Load balancers:** `[server] SSH_SERVER_USE_PROXY_PROTOCOL = true` reads the client address from the PROXY protocol header on both SSH listeners, so the audit log, rate limits and IP allowlist see it. Connections get TCP keepalives.

A Bitbucket path maps to a repository only if exactly one imported repository has it: two servers imported with the same `KEY/slug` map to neither. Bitbucket's personal repositories (`~user/slug`) and a Bitbucket context path (`/bitbucket/scm/...`) are not mapped.

#### SSH hardening

The built-in SSH server, on both listeners:

- signs with RSA host keys and accepts RSA user signatures only as `rsa-sha2-256`/`rsa-sha2-512`, never as SHA-1 (`ssh-rsa`); this includes certificates, which must also be signed that way;
- refuses DSA (`ssh-dss`) host keys and user keys;
- refuses RSA keys below `[server] SSH_SERVER_MINIMUM_RSA_KEY_SIZE` (2048 bits by default): host keys, the keys users sign in with and the keys of certificate authorities. A refused user key is logged as a warning on the server; the client sees only a failed sign-in.

Clients that can only sign with SHA-1 can't connect: libssh2 before 1.11 (libgit2 and cargo on Ubuntu 22.04, for example), older JGit (Eclipse, some Jenkins plugins), paramiko before 2.9 and OpenSSH before 7.2. Each refusal is logged with the algorithm (`ssh: algorithm "ssh-rsa" not accepted`). `[server] SSH_SERVER_ALLOW_SHA1_RSA = true` lets them in again (SHA-1 signatures for user keys, certificates and RSA host keys) until they are updated; leave it off otherwise.

### Upgrade notes

- **SHA-1 RSA signatures and DSA keys** are refused by the built-in SSH server (see above). Check the server log for `not accepted` after the upgrade, and update the clients it names or turn on `SSH_SERVER_ALLOW_SHA1_RSA` for the time being.
- **Small RSA host keys:** if every host key in `SSH_SERVER_HOST_KEYS` is an RSA key below `SSH_SERVER_MINIMUM_RSA_KEY_SIZE` (an old 1024-bit key, for example), the server refuses to start and says so. Delete the key files to have a new key generated (clients then see a new host key), or lower `SSH_SERVER_MINIMUM_RSA_KEY_SIZE`. Users whose own RSA key is below the minimum can't sign in until they add a larger key; the server logs a warning for each refusal.
- **The name `scm` is reserved:** an existing user or organization named `scm` keeps its account, but git and LFS over HTTP of its repositories in projects (`/scm/<project>/<repo>.git`) now reach Bitbucket paths instead. The server logs a warning naming such an account at startup; rename it.

### Bitbucket's REST API

Scripts and plugins that call Bitbucket's REST API can keep calling it on gitdepo: see [Bitbucket REST API](bitbucket-rest-api.md) for the endpoints it answers and how project keys and slugs map to projects and repositories.

### Tools that link to repositories

gitdepo states what it produces; how another tool reads it is not verified here. Test each on a staging instance before you cut over.

| Tool | What to check or update |
|---|---|
| Jira development links and DVCS | repository URLs and `full_name` now have three segments; untested, test on a staging instance |
| Renovate | repository identifiers in its configuration; the ID API form or the project API form avoids splitting `owner/repo`; untested, test on a staging instance |
| IDE plugins | the remote URL (`git remote set-url`) and any `owner/repo` setting; untested, test on a staging instance |
| Jenkins | job sources and webhook URLs that name `owner/repo`; untested, test on a staging instance |
| Webhook consumers | payloads carry `repository.full_name` with three segments and `html_url`, `clone_url` and `ssh_url` with the project path; code that splits `full_name` on one `/` needs to change; test on a staging instance |

## Not covered yet

Reusable workflow references (`uses: org/repo/...`) find only repositories outside projects.
