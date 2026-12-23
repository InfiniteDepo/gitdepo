# Actions ID tokens

A job with `enable-openid-connect: true` can ask `ACTIONS_ID_TOKEN_REQUEST_URL` for an OpenID Connect ID token, which
it shows to another service (a cloud provider, a package registry) instead of a stored secret. The issuer is
`<ROOT_URL>api/actions`; its discovery document is `/api/actions/.well-known/openid-configuration` and its keys are
at `/api/actions/.well-known/keys`.

## Claims relying parties can trust

Besides the standard claims (`iss`, `sub`, `aud`, `exp`, `iat`, `nbf`) and the run claims listed in the discovery
document (see also [`actions-projects.md`](actions-projects.md) for repositories in projects):

- `ref_protected` is `"true"` when a branch protection rule (of the repository, its project or its organization) or a
  tag protection rule of the repository covers the run's ref when the job starts, and `"false"` otherwise, including
  for pull request refs (`refs/pull/<n>/merge`). Use it with `ref` to accept only tokens from protected branches or
  tags, for example for publishing.
- `jti` is a random identifier, unique for each token. A relying party that remembers the `jti` values it has seen
  until their `exp` can refuse a token used twice.

## Token lifetime

`[actions] ID_TOKEN_EXPIRATION_TIME` is the lifetime in seconds (default 3600). An installation that uses ID tokens
for publishing (packages, images, releases) should set it short, for example 10 minutes:

```ini
[actions]
ID_TOKEN_EXPIRATION_TIME = 600
```

A job asks for a token when it needs one, so a short lifetime costs nothing, and a token that leaks from a job log or
a compromised step is useless sooner. It also shortens how long a rotated key stays published (below).

## Rotating the signing key

```sh
gitdepo actions rotate-id-token-key
```

asks the running server to replace the key in `[actions] ID_TOKEN_SIGNING_PRIVATE_KEY_FILE` with a new one of
`ID_TOKEN_SIGNING_ALGORITHM`. New tokens are signed with the new key at once. The old key is kept next to the key file
as `<key file>.previous.<retire time>.<algorithm>.<random>` and stays in the JWKS, after the new key, until every token
it signed has expired: the retire time is the rotation time plus `ID_TOKEN_EXPIRATION_TIME`, one minute for other
instances to read the new key, and five minutes for clock skew. After that it leaves the JWKS and its file is removed
by the next instance that reads the keys, without any action. Several rotations in a row keep every key that may still
have valid tokens.

Each instance reads the key files again every minute, so with several instances on one data directory (see
[`high-availability.md`](high-availability.md)) a rotation made on any of them reaches all within a minute; tokens
signed meanwhile with the old key verify as usual. Relying parties that cache the JWKS must fetch it again when they
see an unknown `kid`, as OpenID Connect expects.

A rotation is recorded in the audit log as `admin.actions.id_token_key_rotated` with the old and new key IDs and the
retire time.
