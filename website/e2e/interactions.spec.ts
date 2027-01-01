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
  await page.getByRole('navigation', { name: 'Mobile' }).getByRole('link', { name: 'Download' }).click();
  await expect(page).toHaveURL(/\/download\/$/);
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

test('registry filters, search and sort', async ({ page }) => {
  await gotoOk(page, '/registry/');
  const count = page.getByTestId('result-count');
  await expect(count).toHaveText('11 of 11 results');
  await expect(page.getByText(/not reachable right now/)).toBeVisible();
  await page.getByRole('combobox', { name: 'Status' }).selectOption('fails');
  await expect(count).toHaveText('3 of 11 results');
  await expect(page).toHaveURL(/status=fails/);
  await page.getByRole('combobox', { name: 'Accelerator' }).selectOption('GPU');
  await expect(count).toHaveText('1 of 11 results');
  await page.reload(); // the address keeps the filters
  await expect(count).toHaveText('1 of 11 results');
  await expect(page.getByRole('combobox', { name: 'Accelerator' })).toHaveValue('GPU');
  await page.getByRole('searchbox', { name: 'Search' }).fill('no such thing');
  await expect(page.getByText('No results match these filters.')).toBeVisible();
  await page.getByRole('button', { name: 'Clear filters' }).click();
  await expect(count).toHaveText('11 of 11 results');
  await expect(page).toHaveURL(/\/registry\/$/);

  const latency = page.getByRole('columnheader', { name: 'Latency' });
  const first = page.getByRole('table', { name: 'Model and device compatibility' }).getByRole('row').nth(1);
  await latency.getByRole('button').click();
  await expect(latency).toHaveAttribute('aria-sort', 'ascending');
  await expect(first).toContainText('0.78 ms');
  await latency.getByRole('button').click();
  await expect(latency).toHaveAttribute('aria-sort', 'descending');
  await expect(first).toContainText('1.45 s');

  await page.getByRole('searchbox', { name: 'Search' }).fill('SELinux');
  await expect(count).toHaveText('1 of 11 results');
  await page.getByRole('link', { name: 'efficientnet-lite4-int8' }).first().click();
  await expect(page).toHaveURL(/\/registry\/models\/efficientnet-lite4-int8\/$/);
  await expect(page.getByText(/memory-mapped buffer/)).toBeVisible();
});

test('registry on a phone: status and latency in view, filters and sorting at hand @mobile', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 700 });
  await gotoOk(page, '/registry/');
  const row = page.getByRole('table', { name: 'Model and device compatibility' }).getByRole('row').filter({ hasText: 'clip-l14-336' }).first();
  for (const cell of [row.getByRole('cell', { name: 'Works' }), row.getByRole('cell', { name: '1.45 s' })]) {
    const box = (await cell.boundingBox())!;
    expect(box.x).toBeGreaterThanOrEqual(0);
    expect(box.x + box.width).toBeLessThanOrEqual(320);
  }
  const status = page.getByRole('combobox', { name: 'Status' });
  await expect(status).toBeHidden();
  await page.getByRole('button', { name: 'Filters' }).click();
  await status.selectOption('fails');
  await expect(page.getByTestId('result-count')).toHaveText('3 of 11 results');
  await page.getByRole('button', { name: 'Clear filters' }).click();
  await page.getByRole('combobox', { name: 'Sort by' }).selectOption('Latency (p50), descending');
  await expect(page.locator('[data-registry] tbody tr').first()).toContainText('1.45 s');
});

test.describe('without JavaScript', () => {
  test.use({ javaScriptEnabled: false });

  test('the registry is a plain table, and the phone menu is open @mobile', async ({ page, isMobile }) => {
    await gotoOk(page, '/registry/');
    await expect(page.locator('[data-registry] tbody tr')).toHaveCount(11);
    await expect(page.locator('main').locator('button, input, select').filter({ visible: true })).toHaveCount(0);
    if (isMobile) await expect(page.getByRole('navigation', { name: 'Mobile' }).getByRole('link', { name: 'Download' })).toBeVisible();
  });

  test('every width shows one menu', async ({ page }) => {
    for (const width of [390, 800, 1280]) {
      await page.setViewportSize({ width, height: 800 });
      await gotoOk(page, '/');
      await expect(page.getByRole('navigation', { name: /^(Main|Mobile)$/ }).filter({ visible: true }), `${width} px`).toHaveCount(1);
    }
  });

  test('the demo does not say that it is loading', async ({ page }) => {
    await gotoOk(page, '/sandbox/');
    for (const text of ['Send through the hub', 'Join as a node']) await expect(page.getByRole('button', { name: text, exact: true })).toBeVisible();
    await expect(page.getByText('Loading the demo…').filter({ visible: true })).toHaveCount(0);
  });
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
  await expect(page.getByRole('combobox', { name: 'Device' }).locator('option')).toHaveText(['All', 'Acme Box']);
});

test('product page: everything included, each with its documentation, and nothing for sale', async ({ page }) => {
  await gotoOk(page, '/product/');
  await page.getByRole('navigation', { name: 'On this page' }).getByRole('link', { name: 'Everything included' }).click();
  await expect(page).toHaveURL(/#included$/);
  const names = page.locator('#included dt');
  expect(await names.count()).toBeGreaterThan(10);
  await expect(names.getByRole('link')).toHaveCount(await names.count());
  await expect(page.locator('main')).not.toContainText(/marketplace|credits|waitlist/i);
});

test('sandbox: the buttons say that the demo is loading until its script is there', async ({ page }) => {
  let release = () => {};
  const held = new Promise<void>((done) => (release = done));
  await page.route(/\/_astro\/Sandbox\.[^/]+\.js$/, async (r) => {
    await held;
    await r.continue();
  });
  await gotoOk(page, '/sandbox/');
  const buttons = [page.getByTestId('sandbox-send'), page.getByTestId('join-node')];
  for (const b of buttons) {
    await expect(b).toBeDisabled();
    await expect(b.getByText('Loading the demo…')).toBeVisible();
  }
  release();
  for (const b of buttons) await expect(b).toBeEnabled();
  await expect(buttons[0]!).toHaveText('Send through the hub');
  await expect(buttons[1]!).toHaveText('Join as a node');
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

test('sandbox: a failed download says so, and trying again works', async ({ page }) => {
  test.skip(process.env['E2E_SKIP_MODEL'] === '1', 'E2E_SKIP_MODEL=1: in-browser model test skipped');
  const runtime = /\/ort\/[\d.]+\/ort\.bin$/;
  await page.route(runtime, (r) => r.fulfill({ status: 503 }));
  await gotoOk(page, '/sandbox/');
  await page.getByTestId('join-node').click();
  await expect(page.getByTestId('join-card').getByRole('alert')).toContainText('HTTP 503');
  await page.unroute(runtime);
  await page.getByRole('button', { name: 'Try again' }).click();
  await expect(page.getByTestId('join-status')).toContainText('This browser is a node', { timeout: 30_000 });
});

test('download page links the signed GitHub releases and no APK', async ({ page, problems }) => {
  await gotoOk(page, '/download/');
  await expect(page.locator('a[href="https://github.com/kinherd/kinherd/releases"]')).toHaveCount(1);
  await expect(page.getByText('releases/latest/download/install.sh | sh')).toBeVisible();
  await expect(page.locator('a[href$=".apk"]')).toHaveCount(0);
  await expect(page.getByText('not public yet')).toHaveCount(0);
  await gotoOk(page, '/security/release-keys/');
  await expect(page.getByText('9f0a19140a5e6b4f').first()).toBeVisible();
  expect(problems).toEqual([]);
});

test('docs search works (Pagefind under CSP)', async ({ page, problems }) => {
  await gotoOk(page, '/docs/getting-started/introduction/');
  await page.getByRole('button', { name: /Search/ }).first().click();
  await page.locator('.pagefind-ui__search-input').fill('FUSE');
  await expect(page.locator('.pagefind-ui__result').first()).toBeVisible({ timeout: 10_000 });
  expect(problems).toEqual([]);
});

test('use cases page: reachable from nav and landing, a limit and a guide for each, OEM link, sitemap', async ({ page, request }) => {
  await gotoOk(page, '/');
  await page.getByRole('main').getByRole('link', { name: 'use cases' }).click();
  await expect(page).toHaveURL(/\/use-cases\/$/);
  await page.goto('/');
  await page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name: 'Use cases' }).click();
  await expect(page).toHaveURL(/\/use-cases\/$/);
  const cases = page.getByRole('article');
  await expect(cases.getByRole('heading', { level: 2 })).toHaveText([
    'Chat and coding tools',
    'Smart home and cameras',
    'Your own Android app',
    'A small office',
    'Share devices with people you know',
  ]);
  for (const useCase of await cases.all()) {
    await expect(useCase.getByText('Limit:')).toHaveCount(1);
    await expect(useCase.getByRole('link')).toHaveCount(1);
  }
  await expect(page.locator('#smart-home')).toContainText('MQTT bridge');
  await expect(page.locator('#share')).toContainText('Sharing in a group is free');
  await expect(page.locator('main')).not.toContainText(/get paid|platform fee/i);
  await page.getByRole('main').getByRole('link', { name: 'for device makers' }).click();
  await expect(page).toHaveURL(/\/devices\/$/);
  const sitemap = await (await request.get('/sitemap-0.xml')).text();
  expect(sitemap).toContain('/use-cases/');
});
