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
