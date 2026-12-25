// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// @watch start
// modules/markup/drawio/**
// public/assets/vendor/drawio/**
// routers/web/repo/render.go
// routers/web/repo/compare.go
// modules/markup/markdown/transform_image.go
// templates/repo/diff/drawio_*.tmpl
// web_src/js/markup/drawio.js
// web_src/js/markup/external.js
// @watch end

import {expect, type Request} from '@playwright/test';
import {test} from './utils_e2e.ts';

test('draw.io diagram renders in a sandboxed iframe', async ({page}, workerInfo) => {
  const foreign: Request[] = [];
  page.on('request', (req) => {
    const {protocol, hostname} = new URL(req.url());
    // only requests of the diagram's iframe, not e.g. the avatars of the page itself
    if (protocol.startsWith('http') && hostname !== 'localhost' && req.frame() !== page.mainFrame()) foreign.push(req);
  });

  const response = await page.goto('/user2/drawio-test/src/branch/main/docs/arch.drawio');
  expect(response?.status()).toBe(200);

  const iframe = page.locator('iframe.external-render');
  await expect(iframe).toHaveAttribute('sandbox', 'allow-scripts');
  await expect(page.frameLocator('iframe.external-render').getByText('Hello drawio')).toBeVisible();
  await expect.poll(async () => (await iframe.boundingBox())?.height).toBeGreaterThan(100);

  // the HTML label must not run its onerror handler
  const frame = page.frames().find((f) => f.url().includes('/render/'));
  expect(await frame?.evaluate(() => document.title)).not.toBe('pwned');
  // the CSP blocks fetches from outside Forgejo, e.g. the external image in the diagram.
  // Chromium reports them as failed with "csp"; Firefox reports another error, but they must not succeed either.
  for (const req of foreign) {
    if (workerInfo.project.name === 'firefox') {
      await expect.poll(async () => (await req.response()) === null || req.failure() !== null, {message: req.url()}).toBe(true);
    } else {
      await expect.poll(() => req.failure()?.errorText).toBe('csp');
    }
  }
});

test('draw.io SVG renders as an image in Markdown', async ({page}) => {
  const response = await page.goto('/user2/drawio-test/src/branch/main/diagram.md');
  expect(response?.status()).toBe(200);

  const img = page.locator('.file-view.markup img[src$="arch.drawio.svg"]');
  await expect(img).toBeVisible();
  expect(await img.evaluate((el: HTMLImageElement) => el.naturalWidth)).toBe(120);
});

test('draw.io diagram renders inline in Markdown', async ({page}) => {
  const response = await page.goto('/user2/drawio-test/src/branch/main/inline.md');
  expect(response?.status()).toBe(200);

  const iframe = page.locator('.file-view.markup iframe.drawio-embed-frame');
  await expect(iframe).toHaveAttribute('sandbox', 'allow-scripts');
  await expect(iframe).toHaveAttribute('src', '/user2/drawio-test/render/branch/main/docs/flow.drawio');
  await expect(page.frameLocator('.file-view.markup iframe.drawio-embed-frame').getByText('New box')).toBeVisible();
  await expect.poll(async () => (await iframe.boundingBox())?.height).toBeGreaterThan(100);
  // the link stays as a fallback
  await expect(page.locator('.file-view.markup').getByRole('link', {name: 'Flow diagram'})).toHaveAttribute('href', '/user2/drawio-test/media/branch/main/docs/flow.drawio');
});

test('draw.io diagram diff shows both versions side by side', async ({page}) => {
  await page.goto('/user2/drawio-test/commits/branch/main/docs/flow.drawio');
  await page.getByRole('link', {name: 'Patch: docs/flow.drawio-2'}).click();
  await expect(page.locator('#diff-file-boxes')).toBeVisible();

  const before = page.locator('.drawio-diff-before iframe.external-render');
  const after = page.locator('.drawio-diff-after iframe.external-render');
  await expect(before).toHaveAttribute('sandbox', 'allow-scripts');
  await expect(after).toHaveAttribute('sandbox', 'allow-scripts');
  await expect(page.frameLocator('.drawio-diff-before iframe.external-render').getByText('Old box')).toBeVisible();
  await expect(page.frameLocator('.drawio-diff-after iframe.external-render').getByText('New box')).toBeVisible();

  // the source view is one click away
  await page.locator('.diff-file-header .file-view-toggle').first().click();
  await expect(page.locator('.drawio-diff')).toBeHidden();
  await expect(page.locator('.code-diff').getByText('Old box').first()).toBeVisible();
});
