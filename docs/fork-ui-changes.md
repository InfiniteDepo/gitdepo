# Fork UI changes

gitdepo's interface is built on top of Forgejo's (see #71). This file lists every place where gitdepo changes an upstream template, so a manual merge from Forgejo knows what to review.

`custom/templates/` overrides are not used for the built-in look: Forgejo reads `custom/` from the deployment's `CUSTOM_PATH` at run time (`modules/templates/base.go`, `assetfs.Local`), and neither the bindata build nor the container images ship the repository's `custom/` directory. Changes to upstream templates are therefore small in-place edits, listed below; new screens and partials are new files and need no entry.

Upstream blob is `git hash-object` of the upstream file the change was reviewed against. When merging Forgejo, compare the incoming file with that blob, then re-apply the change.

| Local file | Upstream file | Upstream blob | Approach | Why |
|---|---|---|---|---|
| `templates/base/head.tmpl` | `templates/base/head.tmpl` | `cf7c9df8a142078ea4f63a82a16bc290548a6181` | In-place edit (2 lines) | Skip-to-content link before the top bar and its `#main-content` target after it (#73) |
| `templates/base/head_navbar.tmpl` | `templates/base/head_navbar.tmpl` | `1c5102b1ec4ab028aad420175cfb9d8087643723` | In-place edit | Top bar: global search (`base/head_navbar_search`), Issues / Pull requests / Milestones moved into a "Your work" group of the user menu, keyboard shortcuts entry and dialog (`base/shortcuts_dialog`) (#73) |
| `templates/repo/header.tmpl` | `templates/repo/header.tmpl` | `f4cc61962b9b2240268c52aea65a31c1d7d3b4a1` | In-place edit (1 line) | Repository title replaced by `shared/breadcrumbs` (owner / project / repository / section) (#73) |
| `templates/org/header.tmpl` | `templates/org/header.tmpl` | `6d114adf80dabed7353c1b06b03d0d3635313c60` | In-place edit (1 line) | `shared/breadcrumbs` above the organization header (organization / project / section) (#73) |
| `templates/user/settings/layout_head.tmpl` | `templates/user/settings/layout_head.tmpl` | `dce496e7fae1b2190b96e08bd2ee956231cb186b` | In-place edit (1 line) | `shared/breadcrumbs` on user settings pages (#73) |
| `templates/admin/layout_head.tmpl` | `templates/admin/layout_head.tmpl` | `8ba47f2f14aa4db76acbea6b388ba3786274aad3` | In-place edit (1 line) | `shared/breadcrumbs` on site administration pages (#73) |

Outside `templates/`, the app shell (#73) also adds one import each to `web_src/css/index.css` (`shell.css`) and `web_src/js/index.js` (`features/app-shell.js`), the search page flags (`NavbarSearch*`) in `services/context/context.go`, and sets `PageIsRepoGroupSettings` on every project settings route in `routers/web/web.go`.
