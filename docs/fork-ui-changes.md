# Fork UI changes

Every `custom/` template override and every in-place edit of an upstream template made for the UX revamp (#71) and
later; earlier fork edits are not listed yet. When upstream changes a listed file, review the row again against the
new upstream version.

| Local file | Upstream file | Upstream blob | Approach | Why |
| --- | --- | --- | --- | --- |
| `templates/org/settings/options.tmpl` | `templates/org/settings/options.tmpl` | `48b3b189ddd68316cdff858477cef4aa68b1d1cf` | In-place edit: one `{{template "org/settings/pr_template_lock" .}}` line after the main settings form; the form itself is the new file `templates/org/settings/pr_template_lock.tmpl` | Organization pull request template lock (#142) |
