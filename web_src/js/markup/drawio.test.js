import {drawioRenderUrl} from './drawio.js';

test('drawioRenderUrl', () => {
  const base = 'https://example.com/sub/o/r/issues/1';
  expect(drawioRenderUrl('/sub/o/r/media/branch/main/docs/a%20b.drawio', '/sub/o/r', base)).toBe('/sub/o/r/render/branch/main/docs/a%20b.drawio');
  expect(drawioRenderUrl('https://example.com/sub/o/p/r/src/commit/abc/a.drawio.xml?x#y', '/sub/o/p/r', base)).toBe('/sub/o/p/r/render/commit/abc/a.drawio.xml');

  for (const [href, repoLink] of [
    ['https://evil.example/sub/o/r/media/branch/main/a.drawio', '/sub/o/r'],
    // another repository than the page's, whatever the link says
    ['/sub/other/repo/media/branch/main/a.drawio', '/sub/o/r'],
    ['/sub/o/r2/media/branch/main/a.drawio', '/sub/o/r'],
    // not a file link of a diagram
    ['/sub/o/r/media/branch/main/a.drawio.svg', '/sub/o/r'],
    ['/sub/o/r/wiki/raw/a.drawio', '/sub/o/r'],
    ['/sub/o/r/src/branch/main/x', '/sub/o/r'],
    ['/sub/o/r/issues/1/a.drawio', '/sub/o/r'],
    ['/sub/o/r/media/branch/main/%2e%2e/%2e%2e/%2e%2e/%2e%2e/x/y/media/branch/main/a.drawio', '/sub/o/r'],
    ['/sub/o/r/media/branch/main%2F..%2F..%2Fx/a.drawio', '/sub/o/r'],
    ['/sub/o/r/media/branch/main%5c..%5Cx/a.drawio', '/sub/o/r'],
    [`${'java'}script:alert(1)//a.drawio`, '/sub/o/r'],
    // no repository page, or a bad page value
    ['/sub/o/r/media/branch/main/a.drawio', undefined],
    ['/sub/o/r/media/branch/main/a.drawio', '/sub/o/r/'],
    ['/sub/o/r/media/branch/main/a.drawio', `${'java'}script:alert(1)`],
  ]) {
    expect(drawioRenderUrl(href, repoLink, base)).toBeNull();
  }
});
