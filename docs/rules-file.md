# Rules file

A repository can keep its pull request rules in a file, `.gitdepo/rules.yaml`, versioned and reviewed with the code,
as teams coming from Bitbucket with DevSensei do. The file adds to the branch protection set in the UI and by the
organization or project; it never removes anything they ask for.

## Which file applies

- A pull request follows the file of its **target branch**, read at its head each time the pull request is checked.
  When the target branch has no file, the file of the **default branch** applies, so a release branch can carry its own
  rules and the others share the default branch's.
- The file is **never read from the source branch**. A pull request that changes `rules.yaml` is checked against the
  target's current file, and the change takes effect once it is merged. In a stack merge, each pull request is checked
  against the file as the ones merged before it left it.
- An **invalid file blocks every merge** into the branches that read it. The merge box lists the problems, the
  merge check (`GET /repos/{owner}/{repo}/pulls/{index}/merge-check`) and the merge API refuse with the check
  `rules_file`. Pushes are never refused because of the file, so it can always be fixed.
- A pull request that **changes the file to an invalid one** can't be merged (check `rules_file_change`), so a merge
  never leaves a broken file on the branch.
- The problems quote the file, so only users who can read the code see them; others are told that the rules file is
  invalid.
- **Merge queue**: a queue pass reads the file of the target branch before it merges anything, and a group's build
  must pass the file's `buildsGreen` builds as well as the branch rule's required checks.
- **It can only tighten.** The file becomes one more rule next to the repository, project and organization rules,
  and a pull request must pass all of them: a lower count, `buildsGreen: false` or a weaker approval reset in the
  file leave a stricter UI rule as it is. The file's checks also apply to administrators; a force merge doesn't skip
  them (change the file on the target branch instead).

## Format (version 1)

```yaml
version: 1

groups:                          # named lists of reviewers, used as "@@name"
  docs: ["@alice", "@my-org/docs-team"]   # "@user" or "@org/team" (a team of the repository's organization)

branches:                        # every entry whose match names the target branch applies; the strictest value wins
  - match: "main"                # a branch name, a glob as in branch rules, or "regex:" and a regular expression
    checks:
      minApprovals: 2            # approvals from people who can write the code
      codeOwnerApprovals: 1      # that many approvals, and every changed file with owners in CODEOWNERS approved by one
      requireHumanApproval: true # approvals of bot accounts don't count
      buildsGreen: {required: ["ci/build", "ci/test"]}   # or true: every build of the head commit, and at least one
      noNeedsWork: true          # no review requests changes
      tasksResolved: true        # every task of the pull request is done
      conversationsResolved: true
      upToDate: true             # the head branch is not behind the target branch
      resetApprovals: diff       # diff, always or codeOwners: which approvals a change of the pull request resets
  - match: "release/*"
    checks: {minApprovals: 1, buildsGreen: true}

defaultReviewers:                # review requests when a pull request opens, is retargeted or starts to touch paths
  - target: "main"               # as match above
    source: "feature/**"         # optional: a glob over the head branch
    paths: ["docs/**"]           # optional: only when the pull request changes one of these files
    reviewers: ["@@docs", "@bob"]
    pick: {random: 1}            # optional: ask only this many of them (team members one by one), chosen at random
```

- `codeOwnerApprovals` reads `CODEOWNERS` from the target branch, as the approval rules of branch protection do.
- `resetApprovals` uses the modes of the branch rule setting "Dismiss stale approvals": `diff` resets an approval when
  the changes it approved differ, `always` on every push to the source branch, `codeOwners` only approvals of code
  owners of a file whose diff changed. When several rules reset approvals, the strictest mode applies.
- Default reviewers are advisory requests: they never block a merge. Names that don't stand for a user or a team of
  the repository's organization are left out. With `pick`, someone who already reviews or was asked counts as picked,
  so a later push asks nobody new; a request a person removed is never made again.
- Limits: 256 KiB, 100 entries in `branches`, `defaultReviewers` and `groups`, 100 names per list, counts up to 100,
  at most 200 different users and teams in `groups` and `reviewers` together, and no name twice in one list. Unknown
  keys are errors. Names are looked up only when reviews are requested, never for merge checks.

## Checking a file

- The JSON Schema is at `GET /api/v1/rules-file/schema.json`, for editors (for example the YAML language server:
  `# yaml-language-server: $schema=https://<host>/api/v1/rules-file/schema.json`). The server also checks what a
  schema can't, such as patterns and group names.
- `POST /api/v1/repos/{owner}/{repo}/rules-file/validate` checks a file: send `{"content": "..."}` to check a draft,
  or `{"ref": "release/1.2"}` (default: the default branch) to check the file a pull request into that branch would
  follow. The answer has `valid`, `found`, `branch` (where the file was read from) and `errors`. It needs read access
  to the code, and a token with the `write:repository` scope, like the other POST endpoints of a repository.

Not in version 1 yet: merge strategies, push protection (`protect`), tag rules, bot merge permissions and custom
merge checks in an expression language.

## Converting a devsensei.yaml

`gitdepo admin rules convert-devsensei devsensei.yaml [-o .gitdepo/rules.yaml]` converts DevSensei's workflow file
into a rules file: to `-o` (an existing file is replaced only with `--force`), or to stdout. It runs offline, without
a database. The Bitbucket Data Center importer
(`admin bitbucket-import`, see [Projects](projects.md#coming-from-bitbucket-data-center-or-gitlab)) runs the same
conversion for every imported repository with a `devsensei.yaml` at the root of its default branch.

Nothing is dropped silently. Every part the rules file can't express exactly is listed as `not mapped`, `approximated`,
`built in` (gitdepo does it without a rule) or `weaker until CODEOWNERS is written` (listed first), with its place in
the file. The CLI prints the list on stderr, the importer adds it to its report (kind `devsensei`, e-mail addresses
left out), and the converted file carries it as comments at the top. Repeated notes are listed once, and at most 200
are listed, then a count of the rest. Read the list before you rely on the file.

| devsensei.yaml | rules.yaml |
| --- | --- |
| `custom-groups` | `groups`. `alice` and `@alice` become `@alice`; an e-mail address becomes the user who has it (the importer only; the CLI lists it as not mapped); a custom group in a group is expanded. A Bitbucket or reviewer group (`@@group` that is no custom group) is not mapped: a rules file names users and teams. |
| `codeowners.rules` | Not mapped: version 1 has no code owners. Move the lines into `CODEOWNERS` by hand (`!pattern` exclusions and `@@group` owners need rewriting). |
| workflow `conditions` on `destination` (`=`, `~=`, also in an `or:`) | One `branches[].match` per distinct pattern; `=` matches only that name. A `~=` pattern is translated as the importer translates Bitbucket's branch patterns: it matches a suffix of the branch name (`feature/*` also matches `team/feature/x`), a trailing `/` matches everything below (`release/`), and `[`, `\` and `{` are plain characters. A workflow without a destination applies to every branch (`*`), and so does one with a destination no branch pattern stands for (for example `refs/tags/*`, approximated). |
| `minimum-approvals: n` | `checks.minApprovals: n`; above 100, the most a rules file asks, it becomes 100 (approximated) |
| `minimum-successful-builds: n` | `checks.buildsGreen: true` (every build of the head commit succeeded, and there is one); approximated when `n` is more than 1, since builds aren't counted |
| `no-open-tasks` | `checks.tasksResolved: true` |
| `codeowners-check: Check(@@g >= n)` | `checks.codeOwnerApprovals: n`, noted as `weaker until CODEOWNERS is written`: it asks `n` approvals and a code owner from `CODEOWNERS` for every changed file, not `n` approvals of `g` on `g`'s paths, and as long as the repository has no `CODEOWNERS` only the count applies. Write `CODEOWNERS` from `codeowners.rules` first. Other lines (`\|`, `&`, `OverallCheck`, `AllGroupsCheck`) and `fallback-owners` are not mapped. |
| custom checks (`title`, `check`) | `count(approved-by) >= n` (or `> n`; `= n` too, approximated, since more approvals don't block), `count(open-tasks) = 0` and the `builds.*` counts map to the checks above; `not(draft)` and `not(conflicts)` are built in; any other condition is not mapped (version 1 has no custom checks). |
| `add-reviewers` with a list of `members`, `assignment-routing: {random: n}` | `defaultReviewers` with `reviewers` and `pick: {random: n}`, per destination pattern, with `source` from a `source =` or `~=` condition. `members: codeowners` is not mapped (gitdepo asks code owners itself), nor are `least-busy` routing (everyone is asked), `assignment-limit` and `strategy`. |
| conditions on `author` (often to treat bots) | Not mapped: check by hand who they were meant for. |
| `add-comment`, `add-comment-on-files`, `add-checklist`, `decline`, `suggest-description`, `schedule-auto-merge`, `unapprove`, `add-watchers`, `team-approval`, `retrigger-on`, `overrides`, `ignore-directory-scope`, `includes`, `run-schedule`, Jira and other custom attributes, unknown keys | Not mapped. |

A condition the rules file can't express (for example `not(draft)` or `source ~!= 'hotfix/*'`) is left out, so the
workflow's checks apply to more pull requests than in DevSensei: approximated, never weaker. Several workflows on the
same pattern merge into one entry with the strictest values. Anchors in `shared:` are expanded where they are used.

The importer never commits on the default branch: Bitbucket's branch restrictions are imported after the
repositories, so a direct commit would bypass them. It pushes the converted file, as the importing user, to the branch
`gitdepo/devsensei-rules` and opens a pull request into the default branch. A repository that has
`.gitdepo/rules.yaml` already keeps it (`skipped`, nothing converted). When an open pull request from that branch (or
`-2`, `-3`, … up to `-10`) exists, the conversion is `skipped`; when the branch exists without one, the next free name
is used. A branch rule that refuses the push makes the item `failed`, with the reason.
