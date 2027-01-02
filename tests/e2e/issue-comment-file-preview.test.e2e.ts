// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// @watch start
// modules/markup/**
// web_src/js/features/repo-unicode-escape.js
// web_src/js/markup/filepreview.js
// routers/web/misc/markup.go
// @watch end

import {expect} from '@playwright/test';
import {dynamic_id, test} from './utils_e2e.ts';

test.use({user: 'user2'});

test('Escape button in file preview', async ({page}) => {
  await page.goto('/user2/unicode-escaping/src/branch/main/a-file');

  const url = await page.getByRole('link', {name: 'Permalink'}).getAttribute('href');

  const response = await page.goto('/user2/repo1/issues/new');
  expect(response?.status()).toBe(200);

  // Create a new issue
  await page.getByPlaceholder('Title').fill(dynamic_id());
  await page.getByPlaceholder('Leave a comment').fill(`http://localhost:3003${url}#L1`);
  await page.getByRole('button', {name: 'Create issue'}).click();

  await expect(page).toHaveURL(/\/user2\/repo1\/issues\/\d+$/);

  // the page shows the link and a button; the code is asked for only on a click, once
  let asked = 0;
  page.on('request', (request) => {
    if (request.url().includes('/-/file-preview')) asked++;
  });
  await expect(page.locator('.file-preview-box')).toHaveCount(0);
  const show = page.getByRole('button', {name: 'Show code', exact: true});
  await expect(show).toHaveAttribute('aria-expanded', 'false');
  await show.focus();
  await page.keyboard.press('Enter');
  const box = page.locator('.file-preview-box');
  await expect(box).toBeVisible();
  const hide = page.getByRole('button', {name: 'Hide code', exact: true});
  await expect(hide).toHaveAttribute('aria-expanded', 'true');
  await hide.click();
  await expect(box).toBeHidden();
  await page.getByRole('button', {name: 'Show code', exact: true}).click();
  await expect(box).toBeVisible();
  expect(asked).toBe(1);

  await expect(page.locator('table.file-preview.unicode-escaped')).toHaveCount(0);
  await expect(async () => {
    await page.locator('button.toggle-escape-button').click();
    await expect(page.locator('table.file-preview.unicode-escaped')).toHaveCount(1);
  }).toPass();
});
