// SPDX-License-Identifier: Apache-2.0

import { test, expect, gotoOk, hubApi } from './fixtures';

test('header navigation works', async ({ page }) => {
  await gotoOk(page, '/');
  await page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name: 'Registry' }).click();
  await expect(page).toHaveURL(/\/registry\/$/);
  await page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name: 'Docs' }).click();
  await expect(page).toHaveURL(/\/docs\/getting-started\/introduction\/$/);
  await page.getByRole('banner').getByRole('link', { name: 'Kinherd' }).click();
  await expect(page).toHaveURL(/\/$/);
  await page.getByRole('link', { name: 'Try the live demo' }).click();
  await expect(page).toHaveURL(/\/sandbox\/$/);
});

test('mobile menu opens, navigates and closes with Escape @mobile', async ({ page, isMobile }) => {
  test.skip(!isMobile, 'mobile only');
  await gotoOk(page, '/');
  const toggle = page.getByRole('button', { name: 'Menu' });
  await toggle.click();
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');
  await page.keyboard.press('Escape');
  await expect(toggle).toHaveAttribute('aria-expanded', 'false');
  await toggle.click();
  await page.getByRole('navigation', { name: 'Mobile' }).getByRole('link', { name: 'Pricing' }).click();
  await expect(page).toHaveURL(/\/pricing\/$/);
});

test('theme toggle switches and is shared with the docs', async ({ page }) => {
  await page.emulateMedia({ colorScheme: 'light' });
  await gotoOk(page, '/');
  const html = page.locator('html');
  await expect(html).toHaveAttribute('data-theme', 'light');
  await page.getByRole('button', { name: 'Switch to dark theme' }).click();
  await expect(html).toHaveAttribute('data-theme', 'dark');
  await page.goto('/docs/getting-started/introduction/');
  await expect(html).toHaveAttribute('data-theme', 'dark');
});

test('registry filters and sort', async ({ page }) => {
  await gotoOk(page, '/registry/');
  const count = page.getByTestId('result-count');
  await expect(count).toHaveText('11 of 11 results');
  await expect(page.getByText(/not reachable right now/)).toBeVisible();
  await page.getByLabel('Status').selectOption('fails');
  await expect(count).toHaveText('3 of 11 results');
  await expect(page).toHaveURL(/status=fails/);
  await page.getByLabel('Accelerator').selectOption('GPU');
  await expect(count).toHaveText('1 of 11 results');
  await page.getByRole('button', { name: 'Clear filters' }).click();
  await page.getByLabel('Search').fill('SELinux');
  await expect(count).toHaveText('1 of 11 results');
  await page.getByRole('link', { name: 'efficientnet-lite4-int8' }).first().click();
  await expect(page).toHaveURL(/\/registry\/models\/efficientnet-lite4-int8\/$/);
  await expect(page.getByText(/memory-mapped buffer/)).toBeVisible();
});

test('registry shows live data from the hub when it answers', async ({ page }) => {
  await page.route(hubApi('registry$'), (r) =>
    r.fulfill({
      contentType: 'application/json',
      body: JSON.stringify({ results: [{ model: 'live-only-model', version: '1', device: { manufacturer: 'Acme', model: 'Box', soc: 'X' }, backend: 'cpu', status: 'works', p50ms: 3, date: '2026-11-18', source: 'auto' }], count: 1 }),
    }),
  );
  await gotoOk(page, '/registry/');
  await expect(page.getByText('Live from the hub’s public registry')).toBeVisible({ timeout: 15_000 });
  await expect(page.getByRole('link', { name: 'live-only-model' })).toBeVisible();
});

test('product page: the marketplace reads "not open yet" when the hub answers 403 market_disabled', async ({ page }) => {
  await page.route(hubApi('market$'), (r) =>
    r.fulfill({
      status: 403,
      contentType: 'application/json',
      body: JSON.stringify({ error: { code: 'market_disabled', message: 'the marketplace is off on this hub' } }),
    }),
  );
  await gotoOk(page, '/product/#marketplace');
  const status = page.getByTestId('market-status');
  await expect(status).toHaveAttribute('data-state', 'disabled', { timeout: 15_000 });
  await expect(status).toContainText('Marketplace not open yet');
  await expect(status).toContainText('Confirmed by the hub');
});

test('product page: the marketplace status says so when the hub cannot be reached', async ({ page }) => {
  await gotoOk(page, '/product/#marketplace');
  const status = page.getByTestId('market-status');
  await expect(status).toHaveAttribute('data-state', 'unavailable', { timeout: 15_000 });
  await expect(status).toContainText('Marketplace not open yet');
  await expect(status).toContainText('could not check the live status');
});

test('sandbox: simulated route through the hub, with failover', async ({ page }) => {
  await gotoOk(page, '/sandbox/');
  await expect(page.getByText('Your photo never leaves this browser.')).toBeVisible();
  const explanation = page.getByTestId('sandbox-explanation');
  await expect(explanation).toContainText('Living Room TV · NPU chosen: efficientnet-lite4-int8 works with tweaks');
  await page.getByTestId('sandbox-send').click();
  await expect(page.getByTestId('simulated-result')).toBeVisible({ timeout: 10_000 });
  await expect(page.getByTestId('simulated-result')).toContainText('"servedBy": "living-room-tv"');
  // Take the TV offline: nobody else has EfficientNet-Lite4.
  await page.getByRole('button', { name: /Living Room TV · NPU .*take offline/ }).click();
  await expect(explanation).toContainText('No online node can run efficientnet-lite4-int8');
  // MobileNetV2 goes to the Pixel (0.78 ms on NNAPI).
  await page.getByLabel('2. Choose a model and send').selectOption('mobilenet-v2-int8');
  await expect(explanation).toContainText('Pixel 7 Pro · GPU chosen: mobilenet-v2-int8 works on nnapi, 0.78 ms');
});

test('sandbox: the browser joins as a node and classifies a photo locally', async ({ page }) => {
  test.skip(process.env['E2E_SKIP_MODEL'] === '1', 'E2E_SKIP_MODEL=1: in-browser model test skipped');
  const external: string[] = [];
  page.on('request', (r) => {
    const u = new URL(r.url());
    if (u.hostname !== '127.0.0.1') external.push(r.url());
    if (r.method() !== 'GET') external.push(`${r.method()} ${r.url()}`);
  });
  await gotoOk(page, '/sandbox/');
  await page.getByTestId('join-node').click();
  await expect(page.getByTestId('join-status')).toContainText('This browser is a node', { timeout: 30_000 });
  await page.getByTestId('sandbox-send').click();
  const labels = page.getByTestId('browser-labels');
  await expect(labels).toBeVisible({ timeout: 15_000 });
  await expect(labels.locator('li').first()).toContainText('golden retriever');
  await expect(labels.locator('li')).toHaveCount(5);
  // the photo never left the browser: no request to another host, no upload
  expect(external).toEqual([]);
});

test('waitlist: validation, honeypot hidden, graceful error when the hub is down', async ({ page }) => {
  let posted: unknown = null;
  await gotoOk(page, '/waitlist/');
  await page.getByRole('button', { name: 'Join the waitlist' }).click();
  await expect(page.getByText('Enter your email address.')).toBeVisible();
  await expect(page.getByLabel('Website')).toBeHidden();
  await page.getByLabel(/Work or personal email/).fill('me@example.com');
  await page.getByRole('checkbox').check();
  await page.getByRole('button', { name: 'Join the waitlist' }).click();
  await expect(page.getByTestId('waitlist-error')).toContainText('could not reach the server');
  // now the hub answers
  await page.route(hubApi('waitlist$'), async (r) => {
    posted = r.request().postDataJSON();
    await r.fulfill({ status: 202, contentType: 'application/json', body: '{"ok":true,"message":"Thanks, you are on the list."}' });
  });
  await page.getByRole('button', { name: 'Join the waitlist' }).click();
  await expect(page.getByTestId('waitlist-success')).toBeVisible();
  expect(posted).toEqual({ email: 'me@example.com', name: '', company: '', useCase: '', consent: true, website: '' });
});

test('download page links to the hub’s latest stable release files', async ({ page, problems }) => {
  // Absolute: the site's own host (kinherd.dev, a site-only host) does not serve /downloads/; the hub's host does.
  await gotoOk(page, '/download/');
  await expect(page.getByTestId('apk-litert2')).toHaveAttribute('href', 'https://hub.example.com/downloads/latest/app-litert2-release.apk');
  await expect(page.getByTestId('apk-nnapi')).toHaveAttribute('href', 'https://hub.example.com/downloads/latest/app-nnapi-release.apk');
  await expect(page.getByRole('link', { name: 'SHA256SUMS.sig' })).toHaveAttribute('href', 'https://hub.example.com/downloads/latest/SHA256SUMS.sig');
  await expect(page.getByText('curl -fsSL https://hub.example.com/install.sh | sh').first()).toBeVisible();
  await expect(page.getByText(/Play Protect may warn/)).toBeVisible();
  expect(problems).toEqual([]);
});

test('docs search works (Pagefind under CSP)', async ({ page, problems }) => {
  await gotoOk(page, '/docs/getting-started/introduction/');
  await page.getByRole('button', { name: /Search/ }).first().click();
  await page.locator('.pagefind-ui__search-input').fill('FUSE');
  await expect(page.locator('.pagefind-ui__result').first()).toBeVisible({ timeout: 10_000 });
  expect(problems).toEqual([]);
});

test('use cases page: reachable from nav and landing, badges, OEM link, sitemap', async ({ page, request }) => {
  await gotoOk(page, '/');
  await page.getByRole('main').getByRole('link', { name: 'use cases' }).click();
  await expect(page).toHaveURL(/\/use-cases\/$/);
  await page.goto('/');
  await page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name: 'Use cases' }).click();
  await expect(page).toHaveURL(/\/use-cases\/$/);
  const titles = await page.locator('article h2').allTextContents();
  expect(titles).toEqual([
    'Smart home & cameras',
    'Collector & scanner apps',
    'Privacy-first consumer apps',
    'Office & edge fleets',
    'Retail “AI showroom”',
    'Share your devices, maybe get paid',
  ]);
  const badges = await page.locator('article [data-badge]').evaluateAll((els) => els.map((e) => e.getAttribute('data-badge')));
  expect(badges).toEqual(['Available', 'Pilot', 'Available', 'Available', 'Pilot', 'Planned']);
  await expect(page.locator('#smart-home')).toContainText('MQTT bridge');
  await expect(page.locator('#privacy-apps')).toContainText('cosine 1.000000');
  await expect(page.getByTestId('earn-honesty')).toContainText('not much per job');
  await page.getByRole('link', { name: 'AI-ready devices', exact: true }).click();
  await expect(page).toHaveURL(/\/devices\/$/);
  const sitemap = await (await request.get('/sitemap-0.xml')).text();
  expect(sitemap).toContain('/use-cases/');
});
