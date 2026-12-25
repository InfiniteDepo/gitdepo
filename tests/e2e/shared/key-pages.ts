// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

import type {Page} from '@playwright/test';

// The key pages of #79, scanned for accessibility (a11y-pages) and screenshot (visual-pages).
export type KeyPage = {name: string, path: string, user: string | null};

export const keyPages: KeyPage[] = [
  {name: 'login', path: '/user/login', user: null},
  {name: 'explore', path: '/explore/repos?sort=alphabetically', user: null},
  {name: 'dashboard', path: '/', user: 'user2'},
  {name: 'repo home', path: '/user2/repo1', user: 'user2'},
  {name: 'file view', path: '/user2/repo1/src/branch/master/README.md', user: 'user2'},
  {name: 'issue list', path: '/user2/repo1/issues', user: 'user2'},
  {name: 'issue view', path: '/user2/repo1/issues/1', user: 'user2'},
  {name: 'pr conversation', path: '/user2/repo1/pulls/5', user: 'user2'},
  {name: 'pr files', path: '/user2/repo1/pulls/5/files', user: 'user2'},
  {name: 'user settings', path: '/user/settings', user: 'user2'},
  {name: 'repo settings', path: '/user2/repo1/settings', user: 'user2'},
  {name: 'org home', path: '/org3', user: 'user2'},
  {name: 'admin dashboard', path: '/admin', user: 'user1'},
];

// useTheme makes the page load another theme's stylesheet, without changing any user setting.
// Call it before page.goto: a stylesheet swapped after the first layout leaves overflow menus
// laid out for the old one, which differs by a pixel from run to run.
export async function useTheme(page: Page, theme: string) {
  await page.route(/\/css\/theme-[^/?]+\.css/, (route) => route.continue({
    url: route.request().url().replace(/theme-[^/?]+\.css/, `theme-${theme}.css`),
  }));
}
