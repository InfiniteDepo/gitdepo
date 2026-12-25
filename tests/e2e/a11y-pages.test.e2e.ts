// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Accessibility (axe) scan of the key pages, light and dark (#79).

// @watch start
// templates/**
// web_src/css/**
// @watch end

import {expect} from '@playwright/test';
import {test, timeoutScale} from './utils_e2e.ts';
import {AxeBuilder} from '@axe-core/playwright';
import {accessibilityCheck} from './shared/accessibility.ts';
import {keyPages} from './shared/key-pages.ts';

// The app shell (navbar, repository and organization headers, footer) belongs to #73; its violations
// (stopwatch link attributes, watch button holding a link, footer outside a landmark, language menu)
// are listed there and fixed with the shell.
const shell = ['#navbar', '.secondary-nav', 'footer.page-footer'];
// Fomantic dropdowns put role=menu on the trigger and keep the menu items hidden until opened, which
// breaks these rules on every dropdown; the pattern is shared by all of them and needs its own change.
// The main scan leaves these rules out, a second scan runs them everywhere but on such dropdowns.
const dropdown = '.ui.dropdown[role=menu]';
const dropdownRules = ['aria-required-children', 'aria-allowed-role', 'button-name'];
// accessibilityCheck fails on a violation of any impact; these moderate rules are off until fixed.
const moderate = ['page-has-heading-one', 'region', 'heading-order'];

for (const keyPage of keyPages) {
  test.describe(keyPage.name, () => {
    test.use({user: keyPage.user});

    test('has no accessibility violations', async ({page}) => {
      const response = await page.goto(keyPage.path);
      expect(response?.status()).toBe(200);
      // (the disabled rules are copied per call: accessibilityCheck appends to the list it gets)
      await accessibilityCheck({page}, [], shell, [...moderate, ...dropdownRules]);
      await expect(async () => {
        let scanner = new AxeBuilder({page}).withRules(dropdownRules).exclude(dropdown);
        for (const region of shell) scanner = scanner.exclude(region); // one by one: an array is a shadow DOM path
        expect((await scanner.analyze()).violations).toEqual([]);
      }).toPass({timeout: 2000 * timeoutScale});
    });
  });
}
