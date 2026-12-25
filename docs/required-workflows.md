# Required workflows

An organization owner adds a required workflow in Organization settings → Actions → Required workflows, or with
`POST /api/v1/orgs/{org}/actions/required_workflows` (list with `GET`, remove with `DELETE …/{id}`). It is a workflow
file of a repository of the organization (the source) that runs on the pull requests of the repositories it targets
(all, selected, or a name pattern), into the base branches it names (every branch when none), and must pass before
they merge.

## When it runs

A pull request that is opened, reopened, pushed to, or moved to another base branch gets a run of every required
workflow that applies to it, in the target repository, also when the repository has no workflows of its own, when the
commit asks to skip CI, when the head commit already ran for another pull request, and when the Actions user made the
change. Repository admins can't disable or edit it, and disabling a workflow of the same name in the target doesn't
stop it or its reruns.

Because a change by the Actions user starts a required run, a required workflow that commits to the pull request's
branch starts itself again with every commit. Don't push to the pull request from a required workflow, or make the
step stop when there is nothing to change.

The run's jobs report commit statuses as `<name> / <job> (required)`. Merging is decided from the run itself, never
from those statuses (anyone with write access can post a status under any name): the latest run of the workflow
**for that pull request**, at its head commit, for its base branch, with the file read at the commit the pin names
**now**, and made since the pull request last changed its base branch. So a new head, a moved branch or tag pin, or
another base branch needs a new run (push a commit or close and reopen the pull request; a change of the base branch
starts one by itself). A renamed base branch keeps its runs. Site and repository admins have no exemption, auto merge
waits for it like for any other required check, and the stack panel counts it for every pull request of a stack as if
it were on the stack's base branch.

Required workflows gate pull request merges only. Marking a pull request as manually merged and pushing to the
branch directly are not held back by them: restrict those with a branch protection rule of the organization or the
project (restricted pushes), which repository admins can't change either.

The merge box lists the required workflows apart from the commit statuses, with a reason when no run can exist:

- the source repository, ref or file is missing or invalid (`source_missing`): the source was deleted, trashed or
  moved out of the organization, or the file no longer parses, no longer runs on `pull_request`, or uses something
  the pull request could replace (see "What the run gets");
- the pinned branch or tag is no longer protected as a pin needs (`source_unprotected`, see below);
- Actions is off or hidden in the target repository (`actions_disabled`).

Such a pull request stays blocked until the cause is fixed or the required workflow is removed.

Turning Actions off for a repository, or hiding it for the organization or the site, doesn't lift a required workflow:
the pull requests it covers can't merge, and the merge box says why. While Actions is hidden for the organization,
its owners still see the list (Organization settings → Required workflows, and the API's `GET` and `DELETE`) and can
remove a required workflow; adding one needs Actions.

## Pins and who you trust

The ref is stored fully qualified: `refs/heads/<branch>`, `refs/tags/<tag>` or a full commit ID. A short name that
is both a branch and a tag is refused; write it qualified. A pin trusts everyone who may change what it names:

- a commit ID trusts no one;
- a tag trusts whoever may create or move it, so a tag pin needs a tag protection rule of the source that covers the
  tag; who the rule allows is who you trust;
- a branch trusts whoever may push it or merge into it, and the admins of the source repository, who can change its
  rules. A branch pin needs branch protection (repository, project or organization rules) that restricts pushes
  without listing the workflow file among the unprotected files, and that restricts merges with a merge allow-list or
  required approvals.

The protection is checked when the required workflow is added and again for every run and every merge. Use a commit
ID when nobody but the organization's owners should be able to change what runs.

## What the run gets

- It runs in the target repository's context, like its own `pull_request` workflows: fork pull requests need the same
  approval, get no secrets and a read-only token.
- Secrets and variables come from the organization and the instance only, never from the repository or its project,
  and it gets no deployment environment secrets or variables, so a repository admin can't change what the run sees.
- Its jobs run on organization or instance runners only, never on a runner of the target repository.
- The file can't use local actions (`uses: ./…` in a step): they would come from the pull request's checkout. It can
  call local reusable workflows (`uses: ./.forgejo/workflows/x.yml` in a job without `runs-on`), which the server reads
  from the source at the same commit; a job that has both `runs-on` and such a call is refused, because the server
  doesn't expand it. The same rules apply to every local workflow it calls, directly or through another (at most 20
  files). Workflows of other repositories that it calls aren't read for this check: pin them to a commit and keep
  local actions out of them.
- Its ID token and context carry `job_workflow_ref` (`<source>/<path>@<ref>`) and `job_workflow_sha` (the commit the
  file was read at), so a cloud trust policy can tell it from the repository's own workflows.

The file itself isn't secret: the pull request's code can read the steps it runs. Target repository users get no
access to the rest of the source repository, and the run page links to the file only for users who can read it.

## Renames

A repository rename or a branch rename that would stop a required workflow from applying (a name pattern or branch
pattern no longer matching) is refused unless an organization owner or a site admin makes it. A rename the other
way, into a name that a required workflow covers, isn't refused: the open pull requests of that branch or repository
are then blocked until they get their run.

## Limits

- At most 20 required workflows per organization; the name is the check name and unique within the organization.
- At most 50 branch patterns and 1,000 selected repositories per required workflow; the path, the ref and each
  pattern hold at most 255 characters. Refs follow git's rules for ref names.
- Branch patterns match the base branch by its name only; they don't look at branch protection or the default branch.
- Repositories in a project can't be selected yet, and a name pattern matches the repository's name without its
  project.
- There are no instance-wide required workflows yet.
- Pull requests opened before a required workflow was added get a run at their next push, reopen or base change; there
  is no "run now" yet.
