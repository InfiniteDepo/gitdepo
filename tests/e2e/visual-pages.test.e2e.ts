// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Visual regression of the key pages in the company themes (#79). Screenshots are only
// compared with VISUAL_TEST set; the Chromium baselines are in tests/e2e/test-snapshots/
// (see tests/e2e/README.md, "Visual testing").

// @watch start
// templates/**
// web_src/css/**
// @watch end

import {expect} from '@playwright/test';
import {test} from './utils_e2e.ts';
import {screenshot} from './shared/screenshots.ts';
import {keyPages, useTheme} from './shared/key-pages.ts';

// Every page in the light theme; dark and high contrast on a few pages, to keep the baselines small.
const otherThemes = new Set(['login', 'repo home', 'pr files']);

for (const keyPage of keyPages) {
  test.describe(keyPage.name, () => {
    test.use({user: keyPage.user});

    const themes = otherThemes.has(keyPage.name) ? ['company-light', 'company-dark', 'company-high-contrast'] : ['company-light'];
    for (const theme of themes) {
      test(theme, async ({page}) => {
        await useTheme(page, theme);
        const response = await page.goto(keyPage.path);
        expect(response?.status()).toBe(200);
        await screenshot(page);
      });
    }
  });
}
