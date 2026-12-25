import {drawioRenderUrl} from './drawio.js';

test('drawioRenderUrl', () => {
  const base = 'https://example.com/sub/o/r/issues/1';
  expect(drawioRenderUrl('/sub/o/r/media/branch/main/docs/a%20b.drawio', '/sub/o/r', base)).toBe('/sub/o/r/render/branch/main/docs/a%20b.drawio');
  expect(drawioRenderUrl('https://example.com/sub/o/p/r/src/commit/abc/a.drawio.xml?x#y', '/sub/o/p/r', base)).toBe('/sub/o/p/r/render/commit/abc/a.drawio.xml');

  for (const [href, repoLink] of [
    ['https://evil.example/sub/o/r/media/branch/main/a.drawio', '/sub/o/r'],
    ['/sub/o/r2/media/branch/main/a.drawio', '/sub/o/r'],
    ['/sub/o/r/media/branch/main/a.drawio.svg', '/sub/o/r'],
    ['/sub/o/r/wiki/raw/a.drawio', '/sub/o/r'],
    ['/sub/o/r/media/branch/main/%2e%2e/%2e%2e/%2e%2e/%2e%2e/x/y/media/branch/main/a.drawio', '/sub/o/r'],
    ['/sub/o/r/media/branch/main/a.drawio', `${'java'}script:alert(1)`],
    ['/sub/o/r/media/branch/main/a.drawio', null],
    [`${'java'}script:alert(1)//a.drawio`, '/sub/o/r'],
  ]) {
    expect(drawioRenderUrl(href, repoLink, base)).toBeNull();
  }
});
