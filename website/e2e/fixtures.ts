// SPDX-License-Identifier: Apache-2.0

import { test as base, expect, type Page } from '@playwright/test';

/** The hub serves this site, so its API calls are same-origin: hubApi('registry') matches /public/v1/registry on any origin. */
export const hubApi = (path = '') => new RegExp(`^https?://[^/]+/public/v1/${path}`);

/** Collects console errors and CSP violations; the hub is unreachable unless a test routes it. */
export const test = base.extend<{ problems: string[]; hubDown: void }>({
  // Every test: the hub's API is unreachable unless the test routes it (the site's same-origin calls would otherwise
  // reach the static test server, which answers 404).
  hubDown: [
    async ({ page }, use) => {
      await page.route(hubApi(), (r) => r.abort('failed'));
      await use();
    },
    { auto: true },
  ],
  problems: async ({ page }, use) => {
    const problems: string[] = [];
    page.on('console', (m) => {
      if (m.type() !== 'error') return;
      const t = m.text();
      // Expected: the hub is blocked in tests, so its fetches fail.
      if (/Failed to load resource|ERR_FAILED|ERR_BLOCKED_BY_CLIENT|net::/.test(t)) return;
      problems.push(t);
    });
    page.on('pageerror', (e) => problems.push(`pageerror: ${e.message}`));
    await page.addInitScript(() => {
      document.addEventListener('securitypolicyviolation', (e) => {
        console.error(`CSP violation: ${e.violatedDirective} ${e.blockedURI}`);
      });
    });
    await use(problems);
  },
});

export async function gotoOk(page: Page, path: string) {
  const res = await page.goto(path);
  expect(res?.status(), path).toBe(200);
}

export { expect };
