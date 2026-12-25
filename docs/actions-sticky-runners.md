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
  sticky matrix are sticky. Each sticky job still needs a runner whose labels cover its `runs-on`.
- A job that calls a reusable workflow (`uses:`) can't be sticky, and the jobs of a reusable workflow are not.
- An ephemeral runner takes one job only, so it pins nothing: a sticky job it takes runs as an ordinary job.
- The run view shows the runner a waiting sticky job is pinned to. A rerun picks a runner anew.
- The key is a gitdepo extension: GitHub refuses workflow files with unknown job keys, so a workflow that uses it is
  for gitdepo only.

## When the runner is lost

Every minute (the `release_lost_sticky_runners` cron task), gitdepo checks the runs whose sticky jobs wait for their
runner. The runner is lost when it was deleted, has been offline for longer than a minute (`RunnerOfflineTime`), or
its labels don't cover the `runs-on` of a waiting sticky job. Then:

- if any waiting sticky job has `fallback: fail` (the default), the waiting sticky jobs fail and the run shows the
  warning "The runner this run is pinned to … was deleted, went offline or can't run job …". The run can be rerun.
- if they all have `fallback: any`, the run is unpinned and shows a warning; the next matching runner takes the jobs
  and the remaining sticky jobs are pinned to it.

Jobs never wait for a lost runner for longer than about two minutes.

## Not done yet

- The runner doesn't keep the workspace between the sticky jobs of a run yet (a runner change); today sticky
  only keeps the runner's own caches and build directories outside the job workspace.
