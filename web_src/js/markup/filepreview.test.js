import {toggleFilePreview} from './filepreview.js';
import {GET} from '../modules/fetch.js';

vi.mock('../modules/fetch.js', () => ({GET: vi.fn()}));

function setup() {
  document.body.innerHTML = `<p><a href="http://localhost/o/r/src/commit/abc/f.go#L1">f.go</a><button type="button" class="file-preview-toggle" aria-expanded="false"
    data-link="http://localhost/o/r/src/commit/abc/f.go#L1" data-context="o/r" data-show-text="Show code" data-hide-text="Hide code" data-error-text="No code">Show code</button> after</p>`;
  return document.querySelector('button');
}

test('the first click loads the box, later clicks only hide and show it', async () => {
  GET.mockReset();
  GET.mockResolvedValue({ok: true, text: () => Promise.resolve('<div class="file-preview-box">code</div>')});
  const button = setup();

  await toggleFilePreview(button);
  expect(GET).toHaveBeenCalledTimes(1);
  expect(GET.mock.calls[0][0]).toEqual(`/-/file-preview?link=${encodeURIComponent('http://localhost/o/r/src/commit/abc/f.go#L1')}&context=${encodeURIComponent('o/r')}`);
  const box = document.querySelector('.file-preview-box');
  expect(button.nextElementSibling).toBe(box);
  expect(box.hidden).toBe(false);
  expect(button.getAttribute('aria-expanded')).toEqual('true');
  expect(button.textContent).toEqual('Hide code');

  await toggleFilePreview(button);
  expect(box.hidden).toBe(true);
  expect(button.getAttribute('aria-expanded')).toEqual('false');
  expect(button.textContent).toEqual('Show code');

  await toggleFilePreview(button);
  expect(box.hidden).toBe(false);
  expect(document.querySelectorAll('.file-preview-box').length).toEqual(1);
  expect(GET).toHaveBeenCalledTimes(1);
});

test('a refusal and a failed request show the same short text, as text', async () => {
  for (const answer of [
    () => Promise.resolve({ok: false, text: () => Promise.resolve('<b>secret</b>')}),
    () => Promise.reject(new Error('offline')),
    // a redirect that fetch followed, such as to the sign-in page, and a page that isn't the box
    () => Promise.resolve({ok: true, redirected: true, text: () => Promise.resolve('<div class="file-preview-box">login</div>')}),
    () => Promise.resolve({ok: true, text: () => Promise.resolve('<html><form>Sign in</form></html>')}),
  ]) {
    GET.mockReset();
    GET.mockImplementation(answer);
    const button = setup();
    button.setAttribute('data-error-text', '<i>No code</i>');

    await toggleFilePreview(button);
    const error = button.nextElementSibling;
    expect(error.className).toEqual('file-preview-error');
    expect(error.textContent).toEqual('<i>No code</i>');
    expect(error.children.length).toEqual(0);
    expect(button.getAttribute('aria-expanded')).toEqual('true');

    await toggleFilePreview(button);
    expect(error.hidden).toBe(true);
    expect(GET).toHaveBeenCalledTimes(1);
  }
});

test('a button written by hand only ever asks this instance', async () => {
  GET.mockReset();
  GET.mockResolvedValue({ok: false, text: () => Promise.resolve('')});
  const button = setup();
  button.setAttribute('data-link', 'https://other.example/-/file-preview?x=1#L1');

  await toggleFilePreview(button);
  expect(GET).toHaveBeenCalledTimes(1);
  expect(GET.mock.calls[0][0]).toMatch(/^\/-\/file-preview\?link=https%3A%2F%2Fother\.example%2F/);
});
