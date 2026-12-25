// App shell: the top bar search (with its "/" shortcut) and the "?" keyboard shortcuts dialog.

// isTyping tells whether a key press belongs to a text field or another editor.
function isTyping(e) {
  const el = e.target;
  if (!(el instanceof Element)) return false;
  return Boolean(el.closest('input, textarea, select, [contenteditable=""], [contenteditable="true"], .monaco-editor, .cm-editor'));
}

export function initAppShellSearch() {
  const form = document.querySelector('#navbar-search');
  if (!form) return;
  const input = form.querySelector('#navbar-search-input');
  const scopes = form.querySelector('#navbar-search-scopes');
  const links = Array.from(scopes.querySelectorAll('a'));
  for (const a of links) a.setAttribute('data-base-href', a.getAttribute('href'));

  const update = () => {
    const q = input.value.trim();
    for (const a of links) {
      const base = a.getAttribute('data-base-href');
      a.setAttribute('href', q ? `${base}?q=${encodeURIComponent(q)}` : base);
    }
    scopes.hidden = !q;
  };
  input.addEventListener('input', update);
  input.addEventListener('focus', update);
  form.addEventListener('focusout', (e) => {
    if (!form.contains(e.relatedTarget)) scopes.hidden = true;
  });
  form.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      scopes.hidden = true;
      input.blur();
    } else if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      if (scopes.hidden) return;
      e.preventDefault();
      const i = links.indexOf(document.activeElement);
      let next = e.key === 'ArrowDown' ? i + 1 : i - 1;
      if (i < 0 && e.key === 'ArrowUp') next = links.length - 1;
      if (next < 0) input.focus();
      else links[Math.min(next, links.length - 1)].focus();
    }
  });
}

export function initAppShellShortcuts() {
  document.addEventListener('keydown', (e) => {
    if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || isTyping(e)) return;
    if (document.querySelector('dialog[open]')) return;
    if (e.key === '/') {
      const input = document.querySelector('#navbar-search-input');
      if (!input || !input.offsetParent) return; // hidden, e.g. in the collapsed mobile menu
      e.preventDefault();
      input.focus();
      input.select();
    } else if (e.key === '?') {
      const dialog = document.querySelector('#shortcuts-dialog');
      if (!dialog) return;
      e.preventDefault();
      dialog.showModal();
    }
  });
}
