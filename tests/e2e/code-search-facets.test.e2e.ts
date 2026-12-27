// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

// @watch start
// templates/shared/search/code/**
// templates/explore/code.tmpl
// routers/common/search.go
// @watch end

import {expect, type Page} from '@playwright/test';
import {test} from './utils_e2e.ts';

const results = '.repo-search-result';
const resultRepos = '.repo-search-result summary .file > a[rel=nofollow]';
const facet = (page: Page, name: string) => page.locator('.flex-text-block a.label', {hasText: name});

// the e2e server indexes the declared repositories (declare_repos_test.go) in the background after it starts:
// wait until both files of user11/code-search-facets are found
async function searchCode(page: Page, q: string) {
  await expect.poll(async () => {
    await page.goto(`/explore/code?q=${encodeURIComponent(q)}`);
    return page.locator(resultRepos, {hasText: /^user11\/code-search-facets$/}).count();
  }, {timeout: 20000}).toBe(2);
}

function query(page: Page): string {
  return new URL(page.url()).searchParams.get('q') ?? '';
}

test('Code search: a language facet adds its filter to the query and removes it again', async ({page}) => {
  await searchCode(page, 'zebrafacet');
  await expect(page.locator(results)).toHaveCount(2);

  await expect(facet(page, 'Markdown')).not.toHaveClass(/primary/);
  await expect(facet(page, 'Go')).toBeVisible();
  await facet(page, 'Markdown').click();
  await expect.poll(() => query(page)).toBe('zebrafacet lang:Markdown');
  await expect(facet(page, 'Markdown')).toHaveClass(/primary/);
  await expect(page.locator(results)).toHaveCount(1);
  await expect(page.locator('.repo-search-result summary .file')).toContainText('notes.md');

  await facet(page, 'Markdown').click();
  await expect.poll(() => query(page)).toBe('zebrafacet');
  await expect(facet(page, 'Markdown')).not.toHaveClass(/primary/);
  await expect(page.locator(results)).toHaveCount(2);
});

test('Code search: repo: in the query narrows the results and stays in the URL', async ({page}) => {
  await searchCode(page, 'zebrafacet');

  const input = page.locator('form.ui.form input[name="q"]');
  await input.fill('zebrafacet repo:^user11/code-search-facets$ lang:Go');
  await input.press('Enter');
  await expect.poll(() => query(page)).toBe('zebrafacet repo:^user11/code-search-facets$ lang:Go');
  await expect(input).toHaveValue('zebrafacet repo:^user11/code-search-facets$ lang:Go');
  await expect(page.locator(results)).toHaveCount(1);
  await expect(page.locator('.repo-search-result summary .file')).toContainText('main.go');

  // a private repository answers like one that doesn't exist, also when named
  for (const q of ['zebrafacet repo:private', 'zebrafacet repo:^user11/nonexistent$']) {
    await page.goto(`/explore/code?q=${encodeURIComponent(q)}`);
    await expect(page.locator(results)).toHaveCount(0);
  }
  await expect(page.locator(resultRepos, {hasText: 'private'})).toHaveCount(0);

  await page.goto(`/explore/code?q=${encodeURIComponent('zebrafacet type:symbol')}`);
  await expect(page.locator('.ui.error.message')).toContainText('type:symbol is not supported yet');
});
