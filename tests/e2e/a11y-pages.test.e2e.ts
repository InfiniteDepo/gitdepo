// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Accessibility (axe) scan of the key pages, light and dark (#79).

// @watch start
// templates/**
// web_src/css/**
// @watch end

import {expect} from '@playwright/test';
import {test} from './utils_e2e.ts';
import {accessibilityCheck} from './shared/accessibility.ts';
import {keyPages} from './shared/key-pages.ts';

// The app shell (navbar, repository and organization headers, footer) belongs to #73; its violations
// (stopwatch link attributes, watch button holding a link, footer outside a landmark, language menu)
// are listed there and fixed with the shell.
const shell = ['#navbar', '.secondary-nav', 'footer.page-footer'];
// Fomantic dropdowns get role=menu on the trigger with the menu items hidden until opened, which axe
// reports as aria-required-children; the pattern is shared by every dropdown and needs its own change.
const dropdowns = ['.ui.dropdown[role=menu]'];
// Only serious and critical violations are in scope (#79); these moderate rules are not checked yet.
// (copied per call: accessibilityCheck appends to the list it gets)
const moderate = ['page-has-heading-one', 'region', 'heading-order'];

for (const keyPage of keyPages) {
  test.describe(keyPage.name, () => {
    test.use({user: keyPage.user});

    test('has no accessibility violations', async ({page}) => {
      const response = await page.goto(keyPage.path);
      expect(response?.status()).toBe(200);
      await accessibilityCheck({page}, [], [...shell, ...dropdowns], Array.from(moderate));
    });
  });
}
