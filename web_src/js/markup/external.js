export function renderExternal() {
  for (const giteaExternalRender of document.querySelectorAll('iframe.external-render:not([data-height-listener])')) {
    giteaExternalRender.setAttribute('data-height-listener', '');
    giteaExternalRender.contentWindow.postMessage({requestOffsetHeight: true}, '*');

    window.addEventListener('message', (event) => {
      if (event.source !== giteaExternalRender.contentWindow) return;
      const height = Number(event.data?.frameHeight);
      if (!height) return;
      giteaExternalRender.height = height;
      giteaExternalRender.style.overflow = 'hidden';
    });

    // A frame that loaded while hidden (e.g. in a folded diff file) was laid out at size 0:
    // load it again once it is shown, and it posts its height again.
    let loadedHidden = false;
    giteaExternalRender.addEventListener('load', () => {
      loadedHidden = giteaExternalRender.offsetWidth === 0;
    });
    new ResizeObserver(() => {
      if (!loadedHidden || giteaExternalRender.offsetWidth === 0) return;
      loadedHidden = false;
      giteaExternalRender.src = giteaExternalRender.src; // eslint-disable-line no-self-assign
    }).observe(giteaExternalRender);
  }
}
