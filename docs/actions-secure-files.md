# Actions secure files

Signing certificates, keystores, provisioning profiles and similar files that jobs download with their own token. A repository's owner (or a site admin) manages them in Settings → Actions → Secure files of the repository or the organization, or through `/api/v1/repos/{owner}/{repo}/actions/secure_files` and `/api/v1/orgs/{org}/actions/secure_files`. They are encrypted at rest; neither the page nor the API ever returns their content.

## Downloading

```yaml
    permissions:
      contents: read
      secure-files: read
    steps:
      - run: |
          curl --fail -H "Authorization: Bearer ${{ forgejo.token }}" -o cert.p12 \
            "${{ forgejo.server_url }}/api/v1/actions/secure_files/cert.p12"
```

- Only the automatic job token of a running job is accepted. A repository's file wins over its organization's of the same name.
- Jobs of pull requests from forks and jobs of reusable workflows get none.
- `secure-files` is a job token permission: without a `permissions:` block a job gets the files; with a block it gets them only if the block lists `secure-files: read` (`write` means read) or is `read-all`/`write-all`. `secure-files: none` or leaving it out answers 403. A reusable workflow's jobs get none in any case.
- Downloads are recorded in the audit log, aggregated per file and job.
- The files count against the owner's quota (`size:assets:all`); an upload over the limit is refused (413).

## Log masking

Text files up to 64 KiB, at most 1 MiB of them per job, are masked in job logs like secrets (and jobs can read them from the secrets context). **Binary files and larger text files are not masked**: a job that prints them, or a decoded form of them, shows them in its log. Don't print a secure file's content.

## Files and SSH keys from Azure Key Vault

A secret that is read from Azure Key Vault (Settings → Actions → Secrets, "Add a reference") has a type. `Text` and `Username and password` are given to the job as secrets (`NAME`, or `NAME_USERNAME` and `NAME_PASSWORD` from a vault value `{"username": "...", "password": "..."}`). `File` and `SSH key` are never in the secrets context: the job downloads them from the same endpoint as a secure file, by the secret's name, and the vault is read at that moment.

```yaml
    permissions:
      contents: read
      secure-files: read
    steps:
      - run: |
          umask 077
          curl --fail -H "Authorization: Bearer ${{ forgejo.token }}" -o "$RUNNER_TEMP/deploy_key" \
            "${{ forgejo.server_url }}/api/v1/actions/secure_files/DEPLOY_KEY"
          ssh -i "$RUNNER_TEMP/deploy_key" deploy@example.com true
```

- `umask 077` makes the file readable by the job's user only (mode 0600); ssh refuses a key that others can read. Write it outside the checkout, and don't print it: a downloaded file is not masked in the log.
- An SSH key is delivered with Unix line ends and a last line break.
- The rules above apply (job token only, `secure-files: read`, no forks, no reusable workflows), and the secret must be ticked for the job in the repository's "Key Vault access" table: without a tick the download answers 403. A secure file of the same name wins.
- A job of a reusable workflow (`uses:`) can't download them, also when its caller is ticked: give such a job a `Text` secret through the caller's `secrets:` instead.
- An environment can't hold a `File` or `SSH key` secret: make it a secret of the repository, the project or the organization.
- A job downloads each of them at most 5 times, one at a time (then 429): keep the file for the later steps instead of downloading it again. The limit is per gitdepo instance: with several instances, each counts the downloads it served. A download that never reached the vault (503: it waited for its turn in vain, because other jobs of the owner were reading secrets) doesn't count; one the vault was asked for and didn't answer in time does.

### Who gets a Key Vault secret

A Key Vault secret, of any type, is given only to the jobs it is ticked for: one tick per repository, workflow file, job and secret. The repository's own secrets are ticked by its admins; those of its organization or project only by an organization owner or a site admin.

**A tick trusts everyone who can write to the repository.** A ticked job gets the secret on every branch and tag and for every way a run starts (push, manual run, schedule), with the workflow file as it is on that branch. So someone with write access can push a branch that changes what the ticked job does with the secret, without a review, as someone who may configure a Jenkins job can use its credentials. Tick a secret only in repositories where that is acceptable.

Mirror repositories and refs other than branches, tags and same-repository pull requests get none, ticked or not:

- a run in a mirror: a mirror's branches come from another server. When a mirror is made a normal repository, the conversion waits for a running sync to end (and asks to try again if it takes long), and the mirror's runs that still wait are cancelled. What the last sync brought in is the repository's content from then on. To convert a state you know, first stop changes from the other server: remove the access of whoever writes there, or change the mirror's address, then wait for the running sync to end and convert;
- a pull request from a fork, or one made by pushing to `refs/for/…` (AGit), which anyone who can read the repository can open. A review of such a pull request runs as a run of that pull request: it waits for the same approval and gets no secrets;
- a run of any other ref. The ref of a pull request, or a commit, counts only in a run of that pull request's own events (`pull_request`, `pull_request_target`, a review, a merged pull request that is closed);
- a run started with a job token (a manual run a job starts, for example);
- a run started by someone who can't write the code of the repository at the time the job starts, or whose account is deactivated or may not sign in by then: a comment or an issue by a reader, a tag or a release by someone who may only write releases, a run started by someone who has lost write access since. If a job is run again, whoever ran it again must be able to write the code too. A scheduled run counts as started by whoever pushed the default branch last, or changed which branch is the default (either makes the repository's schedules again, and that person shows as the run's actor): it gets a secret while that person can still write the code. After a push to the default branch with a job token (a workflow that commits a version bump, say), or after the schedules were made again without a person (unarchiving, turning Actions on, a mirror sync), scheduled runs get none until a person pushes to the default branch. The same person is `github.actor` (and `actor_id`) of the scheduled run, gets the mail when it fails, and counts as the one who started it where an environment prevents self-review: they can't approve its deployments themselves.

Such a job gets an empty value (a download answers 403) and the usual line in its log.

A job of a reusable workflow follows the tick of the job that calls it:

- with `secrets: inherit`, a secret of the called job's own environment overrides the caller's secret of the same name, and a Key Vault secret that is overridden this way is not read;
- with a `secrets:` mapping, the mapping is evaluated first, on the caller's secrets: every Key Vault secret it reads is read, also when the called job's environment then sets a secret of the mapped name.

Names are compared by what the job gets. The closest level wins for each name in the secrets context (environment, repository, project, organization), and for each download name. A `File` or `SSH key` secret gives no name to the secrets context, and `Username and password` gives `NAME_USERNAME` and `NAME_PASSWORD`, so secrets of one name but different types at two levels don't hide each other: with a repository `File` secret `X` and an organization `Text` secret `X`, `secrets.X` is the organization's text and the download `X` is the repository's file. Give secrets of different types different names.

When a project moves to another organization, the ticks of the project's own Key Vault secrets are removed (like its grants): the new organization's owners tick them again. The ticks its repositories had for secrets of the old organization stay stored but do nothing: the repositories no longer get those secrets.

Where only reviewed code may use a secret, don't rely on the tick alone:

- keep write access to the repository small, and protect its branches so that changes need a pull request and approvals;
- put the secret in a deployment environment that allows only protected branches and requires reviewers: the job gets an environment's secrets only after the environment released it.

A site admin's grant decides which vault secrets can be referenced at which level: a secret of a repository needs a grant for that repository, and a grant for an organization or a project allows only the organization's or project's own secrets.

Job logs never name a Key Vault secret. A job that was refused one, or whose secret could not be read, says so with a count or a position and the level of the secret (repository, project or owner: the repository's organization or user), and points to the "Key Vault access" table in the repository's Settings → Actions → Secrets, where the job's ticked and unticked cells show. For site admins and auditors, the audit log (`activity.actions_secret.resolved`, and the tick entries) has the names.
