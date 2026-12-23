# Repository storage layout

Every repository records where its git data is: a **share** (a storage volume) and a **folder** in it, in the `repository` table (`storage_share`, `storage_folder`). Every path to a repository (the git repository, its wiki, SSH, hooks, mirrors, archives, forks) is built from that record, never from the owner and repository names. This is the first part of per-project storage ([#651](https://github.com/InfiniteDepo/gitdepo/issues/651)).

| | Share | Folder | Path |
|---|---|---|---|
| legacy | `""` (the repository root, `[repository] ROOT`) | `<owner>/[<project>/]<name>.git`, lowercase | `ROOT/<owner>/[<project>/]<name>.git` |
| by-id, in a project | `p-<project id>` | `<repository id>.git` | `<shares root>/p-12/345.git` |
| by-id, an organization's repository outside projects | `o-<org id>-direct` | `<repository id>.git` | `<shares root>/o-3-direct/346.git` |
| by-id, a personal repository | `u-<user id>` | `<repository id>.git` | `<shares root>/u-2/347.git` |

The wiki is next to the repository: `<folder without .git>.wiki.git`, e.g. `345.wiki.git`.

## Choosing the layout

```ini
[repository]
; legacy (default) or by-id: where new repositories go
STORAGE_LAYOUT = by-id
; local is the only provider for now
STORAGE_PROVIDER = local
; default: ROOT/.shares, on the repository volume
STORAGE_SHARES_ROOT =
```

The layout only decides where a **new** repository goes. A repository keeps the location recorded for it, so switching the layout moves nothing, and an installation can hold repositories of both layouts. An upgrade records every existing repository at the place it already has (the legacy share and `<owner>/[<project>/]<name>.git`), so nothing moves either.

A recorded location that gitdepo never writes (a share other than lowercase letters, digits and dashes, or a folder that isn't a clean relative path ending in `.git`) is never used: the repository reads as missing and deleting it removes no files. A creation that fails after making its directory removes that directory again.

An adopted repository (Site administration → Unadopted repositories) is always recorded in the legacy layout, since its files are already there.

## Renames and moves

- **by-id:** renaming a repository, its owner (user or organization) or its project only changes the database; the data never moves. A transfer to another owner and a move into or out of a project keep the repository where it is too: its location stays recorded, so it keeps working from its old share. Copying repositories to the share of their new owner or project comes in a later step of #651.
- **legacy:** as before, the directories follow the names: a rename or transfer moves them on disk, and the recorded folder is updated in the same change.

## Providers

`modules/repostorage` defines a provider for shares: create a share, the path it is mounted at, and the bytes it holds. The legacy share is always the repository root and belongs to no provider.

- `local`: each share is a directory under `STORAGE_SHARES_ROOT`, created with the first repository that goes there. The default, `ROOT/.shares`, is on the same volume as the repositories (a user name can't start with a dot, so it can't collide with an owner's directory). A `STORAGE_SHARES_ROOT` that is the repository root, or inside it under a directory not starting with a dot, stops the server at start: renaming or deleting an owner of that name would move or remove every share. On Kubernetes (the Helm chart, kind) that is the `ReadWriteMany` persistence volume every instance mounts; set `config.repository.STORAGE_LAYOUT: by-id` to use it.

Further providers (one Azure Files share per project) come in later steps of #651.

## Backups

`gitdepo dump` includes the repository root, and with it the default shares root. A `STORAGE_SHARES_ROOT` outside the repository root is dumped as `repo-shares` next to `repos`.
