// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// @watch start
// templates/base/head.tmpl
// templates/base/head_navbar.tmpl
// templates/base/head_navbar_search.tmpl
// templates/base/shortcuts_dialog.tmpl
// templates/shared/breadcrumbs.tmpl
// templates/repo/header.tmpl
// templates/org/header.tmpl
// web_src/js/features/app-shell.js
// web_src/css/shell.css
// @watch end

import {randomBytes} from 'node:crypto';
import {expect, type Page} from '@playwright/test';
import {test} from './utils_e2e.ts';
import {screenshot} from './shared/screenshots.ts';
import {accessibilityCheck} from './shared/accessibility.ts';

test.use({user: 'user2'});

// On phones the top bar items are in the menu behind the toggle.
async function openMenu(page: Page, isMobile: boolean) {
  if (isMobile) await page.locator('#navbar-expand-toggle').click();
}

test('skip link moves past the top bar', async ({page}) => {
  await page.goto('/user2/repo1');
  await page.keyboard.press('Tab');
  const skip = page.getByRole('link', {name: 'Skip to content'});
  await expect(skip).toBeFocused();
  await expect(skip).toBeInViewport();
  await page.keyboard.press('Enter');
  await expect(page.locator('#main-content')).toBeFocused();
  // the next Tab goes into the page, not the top bar
  await page.keyboard.press('Tab');
  expect(await page.evaluate(() => Boolean(document.activeElement?.closest('#navbar')))).toBe(false);
});

test('"/" focuses the search and the scopes search the other pages', async ({page, isMobile}) => {
  await page.goto('/user2/repo1/issues');
  await openMenu(page, isMobile);
  const input = page.locator('#navbar').getByRole('searchbox', {name: 'Search'});
  await expect(input).toBeVisible();
  await page.locator('body').press('/');
  await expect(input).toBeFocused();
  await input.fill('repo1');
  const scopes = page.locator('#navbar-search-scopes');
  await expect(scopes).toBeVisible();
  await expect(scopes.getByRole('link', {name: 'Issues'})).toHaveAttribute('href', '/issues?q=repo1');
  await screenshot(page);
  await accessibilityCheck({page}, ['#navbar-search'], [], []);

  await input.press('ArrowDown');
  await expect(scopes.getByRole('link', {name: 'Repositories'})).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(scopes).toBeHidden();

  // Enter searches repositories
  await input.fill('repo1');
  await input.press('Enter');
  await expect(page).toHaveURL('/explore/repos?q=repo1');
  await expect(page.locator('.flex-list').getByRole('link', {name: 'repo1', exact: true})).toBeVisible();
});

test('"/" in a text field types a slash', async ({page}) => {
  await page.goto('/user2/repo1/issues');
  const filter = page.locator('.issue-list-search input[name="q"]');
  await filter.fill('a');
  await filter.press('/');
  await expect(filter).toHaveValue('a/');
  await expect(page.locator('#navbar-search-input')).not.toBeFocused();
});

test('"?" shows the keyboard shortcuts', async ({page, isMobile}) => {
  await page.goto('/user2/repo1');
  await page.locator('body').press('?');
  const dialog = page.getByRole('dialog', {name: 'Keyboard shortcuts'});
  await expect(dialog).toBeVisible();
  await expect(dialog.getByText('Focus the search field')).toBeVisible();
  await accessibilityCheck({page}, ['#shortcuts-dialog'], [], []);
  await screenshot(page);
  await page.keyboard.press('Escape');
  await expect(dialog).toBeHidden();

  // also from the user menu
  await openMenu(page, isMobile);
  await page.locator('#navbar button[commandfor="nav-user-full-dropdown"]').click();
  await page.locator('#nav-user-full-dropdown').getByRole('button', {name: 'Keyboard shortcuts'}).click();
  await expect(dialog).toBeVisible();
});

test('the work links are in the user menu', async ({page, isMobile}) => {
  await page.goto('/user2/repo1');
  await openMenu(page, isMobile);
  await page.locator('#navbar button[commandfor="nav-user-full-dropdown"]').click();
  const menu = page.locator('#nav-user-full-dropdown');
  await expect(menu.getByText('Your work')).toBeVisible();
  await screenshot(page);
  await menu.getByRole('link', {name: 'Pull requests'}).click();
  await expect(page).toHaveURL('/pulls');
});

test('breadcrumbs of a repository and its sections', async ({page}) => {
  await page.goto('/user2/repo1/issues/1');
  const crumbs = page.getByRole('navigation', {name: 'Breadcrumbs'});
  await expect(crumbs).toHaveText('user2/repo1/Issues');
  await expect(crumbs.getByRole('link', {name: 'Issues'})).toHaveAttribute('aria-current', 'page');
  await crumbs.getByRole('link', {name: 'repo1'}).click();
  await expect(page).toHaveURL('/user2/repo1');
  await expect(page.getByRole('navigation', {name: 'Breadcrumbs'})).toHaveText('user2/repo1');

  await page.goto('/org/org3/members');
  await expect(page.getByRole('navigation', {name: 'Breadcrumbs'})).toHaveText('org3/Members');
});

test('breadcrumbs of a repository in a project', async ({page}) => {
  const project = `e2e-shell-${randomBytes(4).toString('hex')}`;
  await page.goto('/org/org3/groups/new');
  await page.getByLabel('Project name').fill(project);
  await page.getByRole('button', {name: 'Create project'}).click();
  await expect(page).toHaveURL(`/org3/${project}`);
  await expect(page.getByRole('navigation', {name: 'Breadcrumbs'})).toHaveText(`org3/${project}`);

  await page.locator('.page-content').getByRole('link', {name: 'New repository'}).click();
  await page.locator('input[name="repo_name"]').fill('api');
  await page.getByRole('button', {name: 'Create repository'}).click();
  await expect(page).toHaveURL(`/org3/${project}/api`);

  await page.goto(`/org3/${project}/api/issues`);
  const crumbs = page.getByRole('navigation', {name: 'Breadcrumbs'});
  await expect(crumbs).toHaveText(`org3/${project}/api/Issues`);
  await accessibilityCheck({page}, ['.repo-header .shell-breadcrumbs'], [], []);
  await screenshot(page);
  await crumbs.getByRole('link', {name: project, exact: true}).click();
  await expect(page).toHaveURL(`/org3/${project}`);

  await page.goto(`/org3/${project}/-/settings`);
  await expect(page.getByRole('navigation', {name: 'Breadcrumbs'})).toHaveText(`org3/${project}/Settings`);
});
