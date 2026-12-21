# Releases

Every merge to `develop` is released once CI on `develop` passes for it, by `.github/workflows/release.yml`. It starts when the CI run of a push to `develop` succeeds, also when a rerun of failed CI jobs succeeds; a merge whose CI fails is not released. A commit that is already part of the latest release (its CI finished after a newer commit was released) is skipped, and so is one when only `docs/` or Markdown files changed since the latest release.

## Versions

Releases are numbered by calendar: `vYYYY.M.N`, for example `v2026.12.0`. There are no leading zeros, and `N` counts from 0 within the UTC month, so the first release of January 2027 is `v2027.1.0`. Every version is valid semver.

The workflow takes the highest `vYYYY.M.*` tag of the current month and adds one, or starts at `.0`. It tags the commit that CI tested, then builds and publishes the image (`.github/workflows/release-image.yml`), and finally creates a GitHub Release with notes generated from the merged pull requests. Runs don't overlap. While one is releasing, GitHub keeps only the newest waiting run, so the merges in between ship together in the next release. Rerunning a release run reuses the tag already on its commit.

## Image

The image is `ghcr.io/infinitedepo/gitdepo`. Each release gets these tags, all on the same scanned digest:

| Tag | Moves |
| --- | --- |
| `vYYYY.M.N` and `YYYY.M.N` | never |
| `YYYY.M` | to the latest release of that month |
| `latest` | to the latest release |
| `sha-<commit>` | never |

The image is tagged only if the Trivy scan finds no fixable critical vulnerabilities. If the scan fails, only `sha-<commit>` is pushed. The workflow still fails, so no GitHub Release is created and the git tag stays.

Copying the image to Azure Container Registry is opt-in. Go to Actions → Release image → Run workflow and set `push-to-acr`; the setup is described at the top of `release-image.yml`. The same form builds any ref, with or without a version. The version must be `vYYYY.M.N` (the `v` is optional).

## The version a server reports

The calendar version is the release name. `gitea --version` prints it as "release name vYYYY.M.N", and the image's `org.opencontainers.image.version` label holds it. The version that the API (`/api/v1/version`, `/api/forgejo/v1/version`), the footer and Actions runners see is unchanged: the Makefile derives it from the commit time with the Gitea compatibility suffix, for example `2612201957-prod+gitea-1.22.0`. A release build reports the `prod` channel even though it builds a detached tag.
