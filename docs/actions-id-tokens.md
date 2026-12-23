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
  for pull request refs (`refs/pull/<n>/head`). Use it with `ref` to accept only tokens from protected branches or
  tags, for example for publishing. A `pull_request_target` run has the base branch as its ref, so it gets `"true"`
  for a protected base branch while it runs for a pull request: check `event_name` as well (for example accept only
  `push`, `release` or `workflow_dispatch`).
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
`ID_TOKEN_SIGNING_ALGORITHM`. The new key is published in the JWKS at once, first, but signs only one minute later:
each instance reads the key files again every minute, so by then every instance sharing the data directory (see
[`high-availability.md`](high-availability.md)) publishes it and accepts tokens signed with it. Until then the old key
keeps signing. An instance that is shown a token with a key ID it doesn't know reads the key files again (at most every
5 seconds) before refusing it, and an instance that can't read the key files for 5 minutes stops signing and accepting
tokens rather than keep using keys that may have been rotated meanwhile.

The old key is kept next to the key file as `<key file>.previous.<retire time>.<algorithm>.<random>` and stays in the
JWKS until every token it signed has expired: the retire time is the rotation time plus one minute (while it still
signs), `ID_TOKEN_EXPIRATION_TIME`, and five minutes for clock skew. After that it leaves the JWKS and its file is
removed by the next instance that reads the keys, without any action. Several rotations in a row keep every key that
may still have valid tokens, and each signs in turn.

Rotation is not revocation: a leaked key stays trusted after the rotation for the token lifetime plus 6 minutes, by
gitdepo and by every relying party that fetches the JWKS, which is one more reason to keep `ID_TOKEN_EXPIRATION_TIME`
short. Relying parties that cache the JWKS must fetch it again when they see an unknown `kid`, as OpenID Connect
expects.

A rotation is recorded in the audit log as `admin.actions.id_token_key_rotated` with the old and new key IDs and the
retire time.
