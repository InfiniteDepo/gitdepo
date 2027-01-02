import {GET} from '../modules/fetch.js';

const {appSubUrl} = window.config;

// The "Show code" button after a link to lines of a file: the first click loads the code box of the link and shows
// it after the button, later clicks hide and show it without another request.
export async function toggleFilePreview(button) {
  if (button.getAttribute('aria-busy') === 'true') return;
  let shown = button.nextElementSibling;
  if (!shown?.matches('.file-preview-box, .file-preview-error')) {
    button.setAttribute('aria-busy', 'true');
    const params = new URLSearchParams({link: button.getAttribute('data-link'), context: button.getAttribute('data-context') ?? ''});
    let html = '';
    try {
      const resp = await GET(`${appSubUrl}/-/file-preview?${params}`);
      // anything but the box itself (a refusal, a redirect to the sign-in page) is shown as a file that can't be shown
      if (resp.ok && !resp.redirected) html = await resp.text();
      if (!html.startsWith('<div class="file-preview-box"')) html = '';
    } catch {}
    button.removeAttribute('aria-busy');
    if (html) {
      button.insertAdjacentHTML('afterend', html);
    } else {
      const error = document.createElement('span');
      error.className = 'file-preview-error';
      error.setAttribute('role', 'status');
      error.textContent = button.getAttribute('data-error-text');
      button.after(error);
    }
    shown = button.nextElementSibling;
    shown.hidden = true;
  }
  shown.hidden = !shown.hidden;
  button.setAttribute('aria-expanded', String(!shown.hidden));
  button.textContent = button.getAttribute(shown.hidden ? 'data-show-text' : 'data-hide-text');
}

export function initMarkupFilePreview() {
  document.addEventListener('click', (e) => {
    const button = e.target.closest?.('.file-preview-toggle');
    if (button) toggleFilePreview(button);
  });
}
