# Fork UI changes

Every `custom/` template override and every in-place edit of an upstream template, so that a merge from Forgejo knows what to review. "Upstream blob" is `git hash-object` of the file under `templates/` as committed, after the edit (what `make lint-upstream-overrides` checks).

| Local file | Upstream file | Upstream blob | Approach | Why |
|---|---|---|---|---|
| `templates/repo/diff/box.tmpl` | `templates/repo/diff/box.tmpl` | `ac4315e84db22677fce7bf6f4bdea51c588139af` | In-place edit (4 lines): `$isDrawio`, the "Diagram" tooltip, and an include of the new `repo/diff/drawio_diff` template | Side-by-side draw.io diagram diff ([#143](https://github.com/InfiniteDepo/gitdepo/issues/143)); the diff box has no extension point for a new file type |
