# gitdepo documentation

- [`features.md`](features.md): every feature gitdepo adds to Forgejo, with the pull requests that added them.
- [`branding.md`](branding.md): every place the rename from Forgejo touches, and how to keep it across upstream merges.
- [`design-tokens.md`](design-tokens.md): the company design tokens and themes.
- [`actions-projects.md`](actions-projects.md): secrets, variables, context names and OIDC claims for repositories in projects.
- [`actions-secure-files.md`](actions-secure-files.md): files jobs download with their token, the `secure-files` job token permission, quotas and what is masked in logs.
- [`actions-test-results.md`](actions-test-results.md): uploading JUnit test results from a job, the Tests tab of a run, flaky tests and test history.
- [`actions-id-tokens.md`](actions-id-tokens.md): Actions ID token claims (`ref_protected`, `jti`), the recommended lifetime and rotating the signing key.
- [`actions-sticky-runners.md`](actions-sticky-runners.md): `sticky:` jobs that stay on one runner per run, and what happens when it is lost.
- [`projects.md`](projects.md): web, git, LFS and API URLs of repositories in projects, redirects, and moving from Bitbucket Data Center.
- [`bitbucket-rest-api.md`](bitbucket-rest-api.md): the Bitbucket Data Center REST API subset under `/rest/`, its endpoints, keys, paging and errors.
- [`audit-log.md`](audit-log.md): the site audit log page, its filters, the API and the exports.
- [`rules-file.md`](rules-file.md): the in-repository rules file `.gitdepo/rules.yaml`, which file applies, its format, and the schema and validate endpoints.
- [`mcp.md`](mcp.md): the MCP server for AI assistants at `/api/mcp`, its authentication, tools and audit entries.
- [`x509-signatures.md`](x509-signatures.md): verifying X.509 (S/MIME) commit and tag signatures, the trust store and revocation checks.
- [`merge-queue.md`](merge-queue.md): the merge queue for protected branches, its settings, the `merge_group` event and the API.
- [`personal-repositories.md`](personal-repositories.md): the site policy for repositories in users' own namespaces.
- [`default-branch-protection.md`](default-branch-protection.md): the protection of the default branch of new repositories, its site and organization settings, and who can relax it.
- [`web-ide.md`](web-ide.md): the Web IDE, its settings, how it is built and deployed, and its Content Security Policy.
- [`code-search.md`](code-search.md): the code indexers, how deleted, trashed and moved repositories leave the index, and the admin reindex and purge actions.
- [`semantic-and-ai-search.md`](semantic-and-ai-search.md): design of AI search, repository chat and semantic code search (#561, #562), for review.
- [`ai.md`](ai.md): the AI provider settings (Site administration → AI) and how requests to providers are sent.
- [`search-engines.md`](search-engines.md): canonical URLs, structured data, robots.txt, sitemap and llms.txt for search engines and AI assistants.
- [`releases.md`](releases.md): the release on every merge to develop, calendar versions and image tags.
- [`git-cache.md`](git-cache.md): the local disk cache of clone and fetch packs (`[git.cache]`), its metrics and purge command.
- [`high-availability.md`](high-availability.md): running several active instances: the locks across instances (`[global_lock]`).
- [`git-pods.md`](git-pods.md): project Git pods on Kubernetes: git over HTTP of a project's repositories in pods of their own, kept by a controller in the instances.
- [`storage-layout.md`](storage-layout.md): where repositories are stored (the legacy and by-id layouts, shares and their providers).
- [`backup-pull-requests-and-purge.md`](backup-pull-requests-and-purge.md): pull request exports and imports, and removing objects rewritten out of history.
- [`performance.md`](performance.md): git push and pull load test against Forgejo, Gitea and Bitbucket Data Center, with 16 to 3,000 users, and what made gitdepo faster.

Forgejo's [documentation](https://forgejo.org/docs/latest/) applies to everything gitdepo inherits.
