# Fork UI changes

Every `custom/` template override and every in-place edit of an upstream template, so that a merge from Forgejo knows what to review. "Upstream blob" is `git hash-object` of the in-tree upstream file under `templates/` that the change was reviewed against.

| Local file | Upstream file | Upstream blob | Approach | Why |
|---|---|---|---|---|
| `templates/repo/diff/box.tmpl` | `templates/repo/diff/box.tmpl` | `9d1138892bfcd5571678daa8d554dd989d12a550` | In-place edit (4 lines): `$isDrawio`, the "Diagram" tooltip, and an include of the new `repo/diff/drawio_diff` template | Side-by-side draw.io diagram diff ([#143](https://github.com/InfiniteDepo/gitdepo/issues/143)); the diff box has no extension point for a new file type |
