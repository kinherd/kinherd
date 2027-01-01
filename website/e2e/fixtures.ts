// SPDX-License-Identifier: Apache-2.0

import { test as base, expect, type Page } from '@playwright/test';

/** Every test: the site is files only, so a page never asks a hub. `problems` collects console errors and CSP violations. */
export const test = base.extend<{ problems: string[]; noHub: void }>({
  noHub: [
    async ({ page }, use) => {
      const calls: string[] = [];
      page.on('request', (r) => /^\/(public|v1|openai)\//.test(new URL(r.url()).pathname) && calls.push(r.url()));
      await use();
      expect(calls).toEqual([]);
    },
    { auto: true },
  ],
  problems: async ({ page }, use) => {
    const problems: string[] = [];
    page.on('console', (m) => m.type() === 'error' && problems.push(m.text()));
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
