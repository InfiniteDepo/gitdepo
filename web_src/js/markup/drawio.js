// The render URL of a draw.io diagram link in rendered Markdown, or null. Only diagrams of
// the page's own repository (repoLink, from the server) are embedded: the link's class and
// href come from the author. The path is checked after the browser resolved it.
export function drawioRenderUrl(href, repoLink = window.config.pageData.repoLink, base = window.location.href) {
  if (!/^(\/[^/\s?#%\\]+)+$/.test(repoLink ?? '')) return null;
  let url;
  try {
    url = new URL(href, base);
  } catch {
    return null;
  }
  if (url.origin !== new URL(base).origin || !url.pathname.startsWith(`${repoLink}/`) || /%2f|%5c|\\/i.test(url.pathname)) return null;
  const m = /^\/(?:src|media|raw)\/((?:branch|tag|commit)\/[^?#]+\.drawio(?:\.xml)?)$/i.exec(url.pathname.slice(repoLink.length));
  if (!m) return null;
  const render = new URL(`${repoLink}/render/${m[1]}`, url.origin);
  if (render.pathname !== `${repoLink}/render/${m[1]}`) return null;
  return render.pathname;
}

// Show each draw.io diagram link in the sandboxed iframe of the "/render" route,
// which serves it on an opaque origin. The link stays below it as a fallback.
export function renderDrawio() {
  for (const link of document.querySelectorAll('.markup a.drawio-embed')) {
    link.classList.remove('drawio-embed');
    const src = drawioRenderUrl(link.getAttribute('href'));
    if (!src) continue;
    const iframe = document.createElement('iframe');
    iframe.className = 'external-render drawio-embed-frame';
    iframe.setAttribute('sandbox', 'allow-scripts');
    iframe.setAttribute('loading', 'lazy');
    iframe.setAttribute('width', '100%');
    iframe.setAttribute('height', '300');
    iframe.setAttribute('frameborder', '0');
    iframe.title = link.textContent;
    iframe.src = src;
    link.before(iframe);
  }
}
