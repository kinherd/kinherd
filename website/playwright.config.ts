// SPDX-License-Identifier: Apache-2.0

import { defineConfig, devices } from '@playwright/test';

const port = 4322;

export default defineConfig({
  testDir: 'e2e',
  timeout: 45_000,
  fullyParallel: true,
  forbidOnly: !!process.env['CI'],
  retries: process.env['CI'] ? 1 : 0,
  reporter: process.env['CI'] ? 'line' : 'list',
  use: { baseURL: `http://127.0.0.1:${port}`, trace: 'retain-on-failure' },
  projects: [
    { name: 'desktop', use: { ...devices['Desktop Chrome'] } },
    { name: 'mobile', use: { ...devices['Pixel 7'] }, grep: /@mobile/ },
  ],
  // Serves the production build (pnpm build first) with the production security headers.
  webServer: { command: `node scripts/serve.mjs ${port}`, url: `http://127.0.0.1:${port}/healthz`, reuseExistingServer: !process.env['CI'] },
});
