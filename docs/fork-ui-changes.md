# Fork UI changes

Every `custom/` template override and every in-place edit of an upstream template is listed here, so a manual Forgejo merge can't silently lose an upstream change.

`Upstream blob` is `git hash-object` of the in-tree upstream file under `templates/` that the change was reviewed against. `make lint-upstream-overrides` (`tools/check-upstream-overrides.sh`) fails when that file changed since, when a listed file is missing, and when a file under `custom/templates/` is not listed. After reviewing an upstream change and updating the override, record the new blob:

```sh
tools/check-upstream-overrides.sh --record custom/templates/<file>
```

For an in-place edit, `Local file` and `Upstream file` are the same path.

| Local file | Upstream file | Upstream blob | Approach | Why |
| --- | --- | --- | --- | --- |
| `templates/repo/clone_buttons.tmpl` | `templates/repo/clone_buttons.tmpl` | `afc3a37c4ab47980bab0b9b6d04124955cea6ddf` | in-place | #79: clone URL input gets an `aria-label` |
| `templates/repo/diff/box.tmpl` | `templates/repo/diff/box.tmpl` | `e2f0dd59f8649bd354d6964eb716323ee737a03e` | in-place | #79: fold-file button gets an `aria-label` |
| `templates/repo/diff/stats.tmpl` | `templates/repo/diff/stats.tmpl` | `7c1e40bcc774c774a1d3d77ff4e8ffc77df82b61` | in-place | #79: `role="img"` on the stats bar, which the tooltip labels |
| `templates/repo/issue/filters.tmpl` | `templates/repo/issue/filters.tmpl` | `d41d520fac196eb18c52467aebd8b14ed848b38f` | in-place | #79: select-all checkbox gets an `aria-label` |
| `templates/repo/issue/view_content/comments.tmpl` | `templates/repo/issue/view_content/comments.tmpl` | `c3594fa1cd2a0c8fe4c4cdc9559e46eb1fa91c21` | in-place | #79: the comment time was a link inside the link of `repo.issues.commented_at` |
| `templates/repo/issue/view_content/sidebar/assignees.tmpl` | `templates/repo/issue/view_content/sidebar/assignees.tmpl` | `d7b9606942ae8b4186d38c1b1eca00f38e69c0f4` | in-place | #79: "assign yourself" link had `role="option"` outside a listbox |
| `templates/repo/settings/options.tmpl` | `templates/repo/settings/options.tmpl` | `e8123a1c8e8a94f872bd17c7334033cc68d3342d` | in-place | #79: empty header cells of the mirror tables are `td` |
