// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Keyboard-only flows (#79): every step is a key press, no click.

// @watch start
// templates/base/**
// templates/user/auth/**
// templates/explore/**
// templates/repo/issue/**
// web_src/js/features/comp/**
// web_src/css/**
// @watch end

import {expect, type Locator, type Page} from '@playwright/test';
import {test, dynamic_id} from './utils_e2e.ts';

// tabTo presses Tab until the target has the focus (it may already have it, e.g. autofocus).
async function tabTo(page: Page, target: Locator, max = 100) {
  for (let i = 0; i < max; i++) {
    if (await target.evaluate((el) => el === document.activeElement)) return;
    await page.keyboard.press('Tab');
  }
  throw new Error(`${target} not reached with ${max} Tab presses`);
}

test.describe('anonymous', () => {
  test.use({user: null});

  test('sign in', async ({page}) => {
    await page.goto('/user/login');
    await tabTo(page, page.locator('#user_name'));
    await page.keyboard.type('user2');
    await page.keyboard.press('Tab');
    await expect(page.locator('#password')).toBeFocused();
    await page.keyboard.type('password');
    await page.keyboard.press('Enter');
    await expect(page).toHaveURL(/\/$/);
    await expect(page.locator('.user-menu, #navbar .avatar').first()).toBeAttached();
  });
});

test.describe('signed in', () => {
  test.use({user: 'user2'});

  test('open a repository', async ({page}) => {
    await page.goto('/explore/repos?q=repo1');
    await tabTo(page, page.locator('a[href$="/user2/repo1"]').first());
    await page.keyboard.press('Enter');
    await expect(page).toHaveURL(/\/user2\/repo1$/);
  });

  test('create an issue', async ({page}) => {
    const title = dynamic_id();
    await page.goto('/user2/repo1/issues/new');
    await tabTo(page, page.locator('#issue_title'));
    await page.keyboard.type(title);
    await tabTo(page, page.locator('.combo-markdown-editor textarea').first());
    await page.keyboard.type('Created with the keyboard only.');
    await tabTo(page, page.getByRole('button', {name: 'Create issue', exact: true}));
    await page.keyboard.press('Enter');
    await expect(page).toHaveURL(/\/user2\/repo1\/issues\/\d+$/);
    await expect(page.locator('#issue-title-display')).toContainText(title);
  });
});
