// SPDX-License-Identifier: Apache-2.0

import { test, expect, gotoOk } from './fixtures';

const pages: [string, RegExp][] = [
  ['/', /Run AI models on the phones, TVs and computers you already own/],
  ['/product/', /How the hub and the nodes fit together/],
  ['/use-cases/', /What you can run on it/],
  ['/registry/', /Compatibility registry/],
  ['/registry/devices/tcl-smart-tv-pro/', /TCL Smart TV Pro/],
  ['/registry/models/clip-l14-336/', /clip-l14-336/],
  ['/sandbox/', /Live demo: how the hub routes a request/],
  ['/open-source/', /Open source and our promise/],
  ['/devices/', /For TV, set-top box and router makers/],
  ['/security/', /Security and privacy/],
  ['/about/', /About this project/],
  ['/changelog/', /Changelog/],
  ['/legal/privacy/', /Privacy notice/],
  ['/download/', /Add a device as a node/],
  ['/legal/terms/', /Terms of use/],
  ['/legal/cookies/', /Cookie notice/],
  ['/docs/getting-started/introduction/', /Introduction/],
  ['/docs/getting-started/hub/', /Run a hub/],
  ['/docs/getting-started/quickstart/', /Quickstart/],
  ['/docs/api/openai/', /OpenAI-compatible API/],
  ['/docs/reference/node-protocol/', /Node protocol/],
  ['/docs/troubleshooting/', /Troubleshooting/],
];

for (const [path, h1] of pages) {
  test(`renders ${path} without errors or CSP violations @mobile`, async ({ page, problems }) => {
    await gotoOk(page, path);
    await expect(page.locator('h1').first()).toHaveText(h1);
    await expect(page).toHaveTitle(/Kinherd/);
    // no horizontal page scroll at any width
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    expect(overflow).toBeLessThanOrEqual(1);
    await page.waitForLoadState('networkidle');
    expect(problems).toEqual([]);
  });
}

test('SEO basics: canonical, OG image, JSON-LD, robots, sitemap, healthz', async ({ page, request }) => {
  await gotoOk(page, '/');
  await expect(page.locator('link[rel=canonical]')).toHaveAttribute('href', /\/$/);
  const og = await page.locator('meta[property="og:image"]').getAttribute('content');
  expect(og).toMatch(/\/og\/home\.png$/);
  expect((await request.get(new URL(og!).pathname)).headers()['content-type']).toBe('image/png');
  const ld = JSON.parse((await page.locator('script[type="application/ld+json"]').textContent()) ?? '[]');
  expect(ld.map((x: { '@type': string }) => x['@type'])).toEqual(['Organization', 'SoftwareApplication']);
  const robots = await (await request.get('/robots.txt')).text();
  expect(robots).toMatch(/Sitemap: .*sitemap-index\.xml/);
  expect(robots, 'OG images must stay crawlable for link previews').not.toMatch(/Disallow: \/og/);
  expect((await request.get('/sitemap-index.xml')).status()).toBe(200);
  const health = await (await request.get('/healthz')).json();
  expect(health).toMatchObject({ ok: true, name: 'ai-website' });
  expect(health.commit).toBeTruthy();
});

test('changelog: dated entries, node releases by tag, Atom feed', async ({ page, request }) => {
  await gotoOk(page, '/changelog/');
  const list = page.getByTestId('changelog');
  await expect(list.locator('[id="node-v0.2.9"] time')).toHaveAttribute('datetime', /^\d{4}-\d{2}-\d{2}$/);
  await expect(list.locator('[id="node-v0.2.9"]')).toContainText('Node v0.2.9');
  const feedHref = await page.locator('link[rel=alternate][type="application/atom+xml"]').getAttribute('href');
  expect(feedHref).toBe('/changelog.xml');
  const res = await request.get(feedHref!);
  expect(res.status()).toBe(200);
  expect(res.headers()['content-type']).toMatch(/xml/);
  const xml = await res.text();
  expect(xml).toContain('<feed xmlns="http://www.w3.org/2005/Atom">');
  expect(xml).toContain('/changelog/#node-v0.2.9</id>');
});

test('unpublished changelog entries are on no page and not in the feed', async ({ page, request }) => {
  const { entries } = await import('../src/data/changelog');
  const hidden = entries.filter((e) => e.published === false && e.tag);
  const feed = await (await request.get('/changelog.xml')).text();
  const list = page.getByTestId('changelog');
  for (const e of hidden) {
    const v = e.tag!.replace('node-v', '');
    await gotoOk(page, '/changelog/'); // the previous entry ended on /download/
    await expect(list.locator(`[id="${e.tag}"]`)).toHaveCount(0);
    await expect(list).not.toContainText(`Node v${v}`);
    await expect(list).not.toContainText(e.title);
    expect(feed).not.toContain(e.tag!);
    expect(feed).not.toContain(e.title);
    await gotoOk(page, '/download/');
    await expect(page.locator('main')).not.toContainText(v);
  }
});

test('unknown pages get the 404 page', async ({ page }) => {
  const res = await page.goto('/does-not-exist/');
  expect(res?.status()).toBe(404);
  await expect(page.locator('h1')).toHaveText('This page does not exist');
});

test('security headers are set', async ({ request }) => {
  const h = (await request.get('/')).headers();
  expect(h['content-security-policy']).toMatch(/script-src 'self' 'wasm-unsafe-eval' 'sha256-/);
  expect(h['content-security-policy']).not.toMatch(/script-src[^;]*'unsafe-inline'/);
  expect(h['content-security-policy']).toMatch(/frame-ancestors 'none'/);
  expect(h['x-content-type-options']).toBe('nosniff');
});

test('text in the architecture diagram is at least 14 px as shown', async ({ page }) => {
  for (const width of [320, 390, 768, 1280]) {
    await page.setViewportSize({ width, height: 800 });
    for (const path of ['/', '/product/']) {
      await gotoOk(page, path);
      const sizes = await page
        .locator('.diagram text')
        .filter({ visible: true })
        .evaluateAll((els) => els.map((el) => parseFloat(getComputedStyle(el).fontSize) * (el as SVGTextElement).getScreenCTM()!.a));
      expect(sizes.length).toBeGreaterThan(10);
      expect(Math.min(...sizes), `${path} at ${width} px`).toBeGreaterThanOrEqual(14);
    }
  }
});

for (const colorScheme of ['light', 'dark'] as const) {
  test(`screenshots in ${colorScheme}: one is shown, with size, alt text and a caption`, async ({ page }) => {
    await page.emulateMedia({ colorScheme });
    for (const path of ['/', '/product/']) {
      await gotoOk(page, path);
      const img = page.locator('figure.shot img').filter({ visible: true });
      await expect(img).toHaveCount(1);
      await img.scrollIntoViewIfNeeded();
      await expect(img).toHaveAttribute('width', /^\d+$/);
      await expect(img).toHaveAttribute('height', /^\d+$/);
      expect((await img.getAttribute('alt'))?.length).toBeGreaterThan(20);
      await expect.poll(() => img.evaluate((el: HTMLImageElement) => el.complete && el.naturalWidth > 0)).toBe(true);
      await expect(img.locator('xpath=../figcaption')).not.toBeEmpty();
    }
  });
}

test('the home page loads only the picture of its theme', async ({ page }) => {
  const loaded: string[] = [];
  page.on('request', (r) => r.url().includes('/screens/') && loaded.push(new URL(r.url()).pathname));
  await page.emulateMedia({ colorScheme: 'dark' });
  await gotoOk(page, '/');
  await page.waitForLoadState('networkidle');
  expect(loaded).toEqual(['/screens/hub-overview-dark.webp']);
});
