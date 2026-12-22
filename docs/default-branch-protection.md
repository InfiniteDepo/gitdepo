# Default branch protection

New repositories get a branch protection rule on their default branch: no direct pushes (changes only through pull
requests), no force pushes and no deletion. It is an ordinary repository rule, marked "Default branch protection" in
**Settings > Branches**, so everything the branch protection rules do (approvals, status checks, merge queue) applies
to it, and the organization-wide rules still apply on top of it.

## Settings

| Level | Where | Values |
|---|---|---|
| Site | **Site administration > Default branch protection**, default from `[repository] DEFAULT_BRANCH_PROTECTION` in app.ini (`true` unless set) | on or off; "Organization owners can relax the protection" |
| Organization | **Organization settings > Branches > Default branch protection of new repositories** (owners) | site setting, on or off |

- A new install protects new repositories. An install that existed before this feature keeps creating unprotected
  repositories until a site administrator turns it on: the migration that added it stored "off" for it. The stored
  setting wins over app.ini, so change it on the page.
- The organization setting overrides the site setting in both directions, for the organization's new repositories
  only. Repositories of individual users follow the site setting. Unless the site lets organization owners relax the
  protection, only a site administrator can choose a setting that leaves the organization's new repositories
  unprotected ("off", or the site setting while that is off).
- Changing a setting never touches existing repositories.

## Which repositories

The rule is created with the repository: created on the web or through the API, generated from a template,
migrated or imported (the rule follows the source's default branch), push-to-create and adopted from disk. Forks and
mirrors are copies of another repository and get no rule. A repository generated from a template with its protected
branches keeps its own default branch protection; the template's rule of the same name is not copied, and copied
rules are ordinary rules.

The first push to an empty repository may still create its default branch (GitLab's "fully protected after initial
push"), on the command line or with the web editor and upload; from then on the rule applies.

## The rule follows the default branch

A repository has at most one default branch protection, always on its default branch. Renaming the default branch
renames the rule. When another branch becomes the default branch (in the settings, through the API, or by the first
push to an empty repository):

- if the branch of the default branch protection doesn't exist (an empty repository's first push to another branch,
  a migration) and the new default branch has no rule, the rule moves there;
- otherwise the old branch keeps its rule as an ordinary rule, with the same settings: its repository admins may
  relax or delete it once the branch is no longer the default branch. The new default branch gets the protection:
  its own rule becomes the default branch protection, with the protection's settings (who may push, delete or
  force-push, the unprotected files) replacing the rule's, or a new rule is created. A rule prepared on a branch
  therefore can't relax the protection when the branch becomes the default branch. The same applies when an empty
  repository's first push goes to a branch that already has a rule.
- When a site administrator has deleted the default branch protection, changing the default branch doesn't bring it
  back.

Only a change of the default branch moves the protection: other repository changes leave the rules alone, so a
deleted default branch protection stays deleted.

## Relaxing it

Repository admins can change the rule's other settings (approvals, status checks, protected files, …). Who may push,
delete or force-push, the unprotected files (a push that only changes them is let through), the branch the rule
protects and deleting the rule are reserved for site administrators, and for the organization's owners when the site
allows it. Anyone else gets "Only a site administrator, or an organization
owner where the site allows it, can relax the default branch protection" (403 in the API). The API shows the rule with
`default_branch_protection: true`.

When the site lets organization owners relax the protection, a user who may create organizations can transfer a
personal repository into an organization of their own and relax it there. Leave the switch off where that matters.

## Audit log

- `admin.setting.changed` (key `repository.default_branch_protection`) for the site setting.
- `org.default_branch_protection.changed` for an organization's setting (`site`, `on`, `off`).
- `repo.branch_protection.created` when a repository gets the rule, `repo.branch_protection.updated` (with
  `default_branch_protection: true` and the changed fields) when it is changed, including when it follows the default
  branch, and `repo.branch_protection.deleted` (with `default_branch_protection: true`) when it is deleted.

## Bitbucket Data Center import

An imported branch restriction on the default branch replaces the default branch protection when the user running the
import may relax it; otherwise the restriction is skipped with "the default branch protection stays" in the report.
