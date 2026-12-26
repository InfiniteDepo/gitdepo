# Sticky runners

A job marked `sticky` runs on the runner that took the first sticky job of the same run, so jobs that build on each
other can reuse what the runner already has (a warm build directory, a tool cache) instead of passing it through
artifacts.

```yaml
jobs:
  build:
    runs-on: big-builder
    sticky: true            # the first sticky job pins the run to the runner that takes it
    steps: [...]
  test:
    needs: build
    runs-on: big-builder
    sticky: true            # only that runner gets it, and it waits for it if it is busy
    steps: [...]
  package:
    needs: test
    runs-on: big-builder
    sticky:
      fallback: any         # if that runner is lost, run on any matching runner instead of failing
    steps: [...]
```

- `sticky: true` is the same as `sticky: {fallback: fail}`; `sticky: false` or no key is an ordinary job.
- Only the jobs marked `sticky` are pinned; the other jobs of the run go to any matching runner. All the jobs of a
  sticky matrix are sticky.
- **The sticky jobs of a run must be able to run on one runner**: give them the same `runs-on` (or labels one runner
  has). The runner that takes the first of them gets all of them; if it lacks the labels of another sticky job, that
  job can't run there and the runner counts as lost (see below).
- A job that calls a reusable workflow (`uses:`) can't be sticky, and the jobs of a reusable workflow are not.
- An ephemeral runner takes one job only, so it pins nothing: it can take a sticky job of a run that isn't pinned yet,
  which then runs as an ordinary job.
- The run view shows the runner a waiting sticky job is pinned to. A rerun picks a runner anew.
- The key is a gitdepo extension: GitHub refuses workflow files with unknown job keys, so a workflow that uses it is
  for gitdepo only.

## When the runner is lost

Every minute (the `release_lost_sticky_runners` cron task), gitdepo checks the runs whose sticky jobs wait for their
runner. The runner is lost when:

- it was deleted;
- it has been offline for `[actions] STICKY_RUNNER_LOST_AFTER` (default `10m`, at least `1m`), counted from its last
  contact with any gitdepo instance, so a short network problem doesn't count. Runners contact gitdepo every few
  seconds, and the check doesn't run when an instance starts, so runners that waited for a restart have reported
  back before it runs;
- it no longer serves the run's repository, for example a repository or organization runner after the repository
  was transferred to another owner;
- its labels don't cover the `runs-on` of a waiting sticky job (the warning names that job).

Then:

- if any waiting sticky job has `fallback: fail` (the default), the waiting sticky jobs fail and the run shows a
  warning that says why. The run can be rerun, and the rerun picks a runner anew.
- if they all have `fallback: any`, the run is unpinned and shows a warning; any matching runner takes the remaining
  sticky jobs. The run is pinned once per attempt: it is not pinned again to the next runner, so it can't move from
  runner to runner.

Sticky jobs wait for a lost runner for at most `STICKY_RUNNER_LOST_AFTER` plus about a minute.

## Not done yet

- The runner doesn't keep the workspace between the sticky jobs of a run yet (a runner change); today sticky
  only keeps the runner's own caches and build directories outside the job workspace.
