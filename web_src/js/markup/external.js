export function renderExternal() {
  for (const giteaExternalRender of document.querySelectorAll('iframe.external-render:not([data-height-listener])')) {
    giteaExternalRender.setAttribute('data-height-listener', '');
    giteaExternalRender.contentWindow.postMessage({requestOffsetHeight: true}, '*');

    const eventListener = (event) => {
      if (event.source !== giteaExternalRender.contentWindow) return;
      const height = Number(event.data?.frameHeight);
      if (!height) return;
      giteaExternalRender.height = height;
      giteaExternalRender.style.overflow = 'hidden';
      window.removeEventListener('message', eventListener);
    };
    window.addEventListener('message', eventListener);
  }
}
