# Required workflows

An organization owner adds a required workflow in Organization settings → Actions → Required workflows, or with
`POST /api/v1/orgs/{org}/actions/required_workflows` (list with `GET`, remove with `DELETE …/{id}`). It is a workflow
file of a repository of the organization (the source) that runs on the pull requests of the repositories it targets
(all, selected, or a name pattern), into the base branches it names (every branch when none), and must pass before
they merge.

## When it runs

A pull request that is opened, reopened, pushed to, or moved to another base branch gets a run of every required
workflow that applies to it, in the target repository, also when the repository has no workflows of its own, when the
commit asks to skip CI, and when the Actions user made the change. Repository admins can't disable or edit it, and
disabling a workflow of the same name in the target doesn't stop it or its reruns.

The run's jobs report commit statuses as `<name> / <job> (required)`. Merging is decided from the run itself, never
from those statuses (anyone with write access can post a status under any name): the latest run of the workflow
**for that pull request**, at its head commit, with the file read at the commit the pin names **now**. So a new head,
or a moved branch or tag pin, needs a new run (push a commit or close and reopen the pull request). Site and
repository admins have no exemption, and auto merge waits for it like for any other required check.

The merge box lists the required workflows apart from the commit statuses, with a reason when no run can exist:

- the source repository, ref or file is missing or invalid (`source_missing`): the source was deleted, trashed or
  moved out of the organization, or the file no longer parses, no longer runs on `pull_request`, or uses a local
  action;
- the pinned branch no longer has a protection rule that restricts pushes (`source_unprotected`);
- Actions is off or hidden in the target repository (`actions_disabled`).

Such a pull request stays blocked until the cause is fixed or the required workflow is removed.

## Pins and who you trust

The ref is stored fully qualified: `refs/heads/<branch>`, `refs/tags/<tag>` or a full commit ID. A short name that
is both a branch and a tag is refused; write it qualified. A pin trusts everyone who may change what it names:

- a commit ID trusts no one;
- a tag trusts whoever may create or move tags in the source;
- a branch trusts whoever may push it, so a branch pin needs a branch protection rule (repository, project or
  organization) that restricts pushes, checked when it is added and again for every run.

## What the run gets

- It runs in the target repository's context, like its own `pull_request` workflows: fork pull requests need the same
  approval, get no secrets and a read-only token.
- Secrets and variables come from the organization and the instance only, never from the repository or its project,
  and it gets no deployment environment secrets or variables, so a repository admin can't change what the run sees.
- Its jobs run on organization or instance runners only, never on a runner of the target repository.
- The file can't use local actions (`uses: ./…`): they would come from the pull request's checkout. It can call local
  reusable workflows (`uses: ./.forgejo/workflows/x.yml`), which are read from the source at the same commit.
- Its ID token and context carry `job_workflow_ref` (`<source>/<path>@<ref>`) and `job_workflow_sha` (the commit the
  file was read at), so a cloud trust policy can tell it from the repository's own workflows.

The file itself isn't secret: the pull request's code can read the steps it runs. Target repository users get no
access to the rest of the source repository, and the run page links to the file only for users who can read it.

## Renames

A repository rename or a branch rename that would stop a required workflow from applying (a name pattern or branch
pattern no longer matching) is refused unless an organization owner or a site admin makes it.

## Limits

- At most 20 required workflows per organization; the name is the check name and unique within the organization.
- Repositories in a project can't be selected yet, and a name pattern matches the repository's name without its
  project.
- There are no instance-wide required workflows yet.
- Pull requests opened before a required workflow was added get a run at their next push, reopen or base change; there
  is no "run now" yet.
