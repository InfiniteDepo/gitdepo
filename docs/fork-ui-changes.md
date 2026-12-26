# Fork UI changes

Every `custom/` template override and every in-place edit of an upstream template is listed here, so a manual Forgejo merge can't silently lose an upstream change.

`Upstream blob` is the git blob of the in-tree upstream file under `templates/` as it is in the index (`git rev-parse :<file>`, the same as `git hash-object` of the committed or staged file), which is what the check hashes. `make lint-upstream-overrides` (`tools/check-upstream-overrides.sh`) fails when that file changed since, when a listed file is missing or not committed, when a cell is empty, when a file has more than one row and when a committed file under `custom/templates/` is not listed. After reviewing an upstream change and updating the override, record the new blob:

```sh
tools/check-upstream-overrides.sh --record <local file>
```

Rules:

- One row per file. When two branches add a row for the same file, the one that merges second keeps a single row (both reasons in `Why`) and runs `--record` for it.
- In-place edits: `Local file` and `Upstream file` are the same path, and `Upstream blob` is the blob of the file after our edit. So every later edit of a listed file, ours or a merge from Forgejo, needs `--record` once it has been reviewed.
- A `custom/` file with no upstream counterpart has `-` as upstream file and blob; nothing is compared.
- `custom/templates/` is not embedded in the binary (bindata embeds `templates/` only), and `custom/` is gitignored. A committed override needs a `.gitignore` exception and still doesn't ship in the binary or image, so in-place edits listed here are the practical way to change an upstream template. Only committed files count for the check: local untracked overrides are ignored.

| Local file | Upstream file | Upstream blob | Approach | Why |
| --- | --- | --- | --- | --- |
| `templates/repo/clone_buttons.tmpl` | `templates/repo/clone_buttons.tmpl` | `afc3a37c4ab47980bab0b9b6d04124955cea6ddf` | in-place | #79: clone URL input gets an `aria-label` |
| `templates/repo/diff/box.tmpl` | `templates/repo/diff/box.tmpl` | `3e26e101e99088f68c656253e3a2ab07c5da4108` | in-place | Side-by-side draw.io diagram diff ([#143](https://github.com/InfiniteDepo/gitdepo/issues/143)); the diff box has no extension point for a new file type (#143: `$isDrawio`, the "Diagram" tooltip and an include of `repo/diff/drawio_diff`); #79: fold-file button gets an `aria-label` |
| `templates/repo/diff/stats.tmpl` | `templates/repo/diff/stats.tmpl` | `7c1e40bcc774c774a1d3d77ff4e8ffc77df82b61` | in-place | #79: `role="img"` on the stats bar, which the tooltip labels |
| `templates/repo/issue/filters.tmpl` | `templates/repo/issue/filters.tmpl` | `d41d520fac196eb18c52467aebd8b14ed848b38f` | in-place | #79: select-all checkbox gets an `aria-label` |
| `templates/repo/issue/view_content/comments.tmpl` | `templates/repo/issue/view_content/comments.tmpl` | `a9804de0bd3c66559a8dc970fea8bb1ae703b05e` | in-place | #79: the comment time was a link inside the link of `repo.issues.commented_at`; avatar links next to the name are decorative; #155: issue type and field change events (merged from develop, reviewed) |
| `templates/repo/issue/view_content/sidebar/assignees.tmpl` | `templates/repo/issue/view_content/sidebar/assignees.tmpl` | `d7b9606942ae8b4186d38c1b1eca00f38e69c0f4` | in-place | #79: "assign yourself" link had `role="option"` outside a listbox |
| `templates/repo/settings/options.tmpl` | `templates/repo/settings/options.tmpl` | `e8123a1c8e8a94f872bd17c7334033cc68d3342d` | in-place | #79: empty header cells of the mirror tables are `td` |
| `templates/base/head_script.tmpl` | `templates/base/head_script.tmpl` | `d6b647770ed96263b074bc14fedc4c73bcf121d2` | in-place | #79: `heading_permalink` string for the markup heading anchors |
| `templates/shared/user/avatarlink.tmpl` | `templates/shared/user/avatarlink.tmpl` | `7519abb314427ef5ddda2701496c033ddd7a6265` | in-place | #79: decorative next to the name, `aria-label` with `named` |
| `templates/org/team/teams.tmpl` | `templates/org/team/teams.tmpl` | `8551627be5c888ad260d45ae4295a105fa5581de` | in-place | #79: member avatars are `named` (no name next to them) |
| `templates/repo/issue/view_content.tmpl` | `templates/repo/issue/view_content.tmpl` | `b6adec438b882051f175035db8e8e2617063ad30` | in-place | #79: avatar links: decorative next to the name, named in the comment form |
| `templates/org/settings/options.tmpl` | `templates/org/settings/options.tmpl` | `f7bdab92e5a98a5e874cf32152794f506a029263` | in-place | #142: one-line include of `org/settings/pr_template_lock` after the main settings form. Organization pull request template lock ([#142](https://github.com/InfiniteDepo/gitdepo/issues/142)); the settings page has no extension point for a new form |
