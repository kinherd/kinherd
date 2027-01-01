// SPDX-License-Identifier: Apache-2.0

import type { APIRequestContext, Page } from '@playwright/test';
import { test, expect } from './fixtures';

/** Runs in the page: everything a reader could not see, name or reach. Empty = fine. */
function audit(): string[] {
  type Rgba = [number, number, number, number];
  const canvas = document.createElement('canvas').getContext('2d', { willReadFrequently: true })!;
  const parse = (colour: string): Rgba => {
    canvas.clearRect(0, 0, 1, 1);
    canvas.fillStyle = colour;
    canvas.fillRect(0, 0, 1, 1);
    const [r, g, b, a] = canvas.getImageData(0, 0, 1, 1).data;
    return [r!, g!, b!, a! / 255];
  };
  const over = (top: Rgba, under: Rgba): Rgba => {
    const mix = (i: 0 | 1 | 2) => top[i] * top[3] + under[i] * (1 - top[3]);
    return [mix(0), mix(1), mix(2), 1];
  };
  const luminance = (c: Rgba) => {
    const [r, g, b] = c.slice(0, 3).map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4));
    return 0.2126 * r! + 0.7152 * g! + 0.0722 * b!;
  };
  const ratio = (a: Rgba, b: Rgba) => {
    const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
    return (hi! + 0.05) / (lo! + 0.05);
  };
  const background = (el: Element | null): Rgba => {
    if (!el) return [255, 255, 255, 1];
    const own = parse(getComputedStyle(el).backgroundColor);
    return own[3] === 1 ? own : over(own, background(el.parentElement));
  };
  const visible = (el: Element) => {
    const r = el.getBoundingClientRect();
    return r.width > 1 && r.height > 1 && el.checkVisibility({ visibilityProperty: true });
  };
  const problems = new Set<string>();

  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  while (walker.nextNode()) {
    const el = walker.currentNode.parentElement;
    const text = walker.currentNode.textContent!.trim();
    if (!text || !el || el instanceof SVGElement || el.closest('noscript, :disabled, [aria-hidden=true]') || !visible(el)) continue;
    const style = getComputedStyle(el);
    const colour = parse(style.color);
    for (let e: Element | null = el; e; e = e.parentElement) colour[3] *= Number(getComputedStyle(e).opacity);
    const bg = background(el);
    const size = parseFloat(style.fontSize);
    const large = size >= 24 || (size >= 18.66 && Number(style.fontWeight) >= 700);
    const c = ratio(over(colour, bg), bg);
    if (c < (large ? 3 : 4.5)) problems.add(`contrast ${c.toFixed(2)}: "${text.slice(0, 40)}"`);
  }

  for (const el of document.querySelectorAll<HTMLInputElement | HTMLSelectElement>('main :is(input, select, textarea)')) {
    if (!visible(el)) continue;
    const c = ratio(parse(getComputedStyle(el).borderTopColor), background(el.parentElement));
    if (c < 3) problems.add(`field edge ${c.toFixed(2)}: ${el.labels?.[0]?.textContent?.trim()}`);
  }

  for (const el of document.querySelectorAll<HTMLElement>('a[href], button, input, select, textarea, summary, [role=button]')) {
    if (!visible(el)) continue;
    const labels = 'labels' in el ? [...((el as HTMLInputElement).labels ?? [])].map((l) => l.textContent) : [];
    const name = [el.ariaLabel, el.textContent, el.title, el.getAttribute('aria-labelledby'), ...labels,
      el.querySelector('img')?.alt, el.querySelector('[aria-label]')?.ariaLabel].join('');
    if (!name.trim()) problems.add(`no name: ${el.outerHTML.slice(0, 80)}`);
  }

  const levels = [...document.querySelectorAll('h1, h2, h3, h4, h5, h6')].filter(visible).map((h) => Number(h.tagName[1]));
  if (levels.filter((l) => l === 1).length !== 1) problems.add(`h1 count: ${levels.join('')}`);
  // Starlight puts its "On this page" h2 before the h1.
  if (!location.pathname.startsWith('/docs/') && levels.some((l, i) => l > (levels[i - 1] ?? 0) + 1)) problems.add(`heading level skipped: ${levels.join('')}`);

  const root = document.documentElement;
  if (root.scrollWidth > root.clientWidth) problems.add(`scrolls sideways: ${root.scrollWidth} in ${root.clientWidth}`);
  return [...problems];
}

async function allPages(request: APIRequestContext) {
  const sitemap = await (await request.get('/sitemap-0.xml')).text();
  const paths = [...sitemap.matchAll(/<loc>([^<]+)<\/loc>/g)].map((m) => new URL(m[1]!).pathname);
  expect(paths.length).toBeGreaterThan(20);
  return [...paths, '/404.html'];
}

async function auditSite(page: Page, scripts = true) {
  const found: Record<string, string[]> = {};
  for (const path of await allPages(page.request)) {
    await page.goto(path);
    // The demo's buttons wait for its script, and one that was just enabled is still on the way to its full colour.
    if (scripts) await expect(page.locator('main button:disabled')).toHaveCount(0);
    await page.evaluate(() => Promise.allSettled(document.getAnimations().filter((a) => a instanceof CSSTransition).map((a) => a.finished)));
    const problems = await page.evaluate(audit);
    if (problems.length) found[path] = problems;
  }
  expect(found).toEqual({});
}

for (const colorScheme of ['light', 'dark'] as const) {
  for (const width of [320, 1280]) {
    test(`every page is readable: ${colorScheme}, ${width} px`, async ({ page }) => {
      test.setTimeout(180_000);
      await page.emulateMedia({ colorScheme, reducedMotion: 'reduce' });
      await page.setViewportSize({ width, height: 800 });
      await auditSite(page);
    });
  }
}

test('every page is readable on paper, printed from dark mode', async ({ page }) => {
  test.setTimeout(180_000);
  await page.emulateMedia({ media: 'print', colorScheme: 'dark' });
  await page.setViewportSize({ width: 794, height: 1123 }); // A4
  await auditSite(page);
});

test.describe('without JavaScript', () => {
  test.use({ javaScriptEnabled: false, colorScheme: 'light', viewport: { width: 390, height: 844 } });

  test('every page is readable', async ({ page }) => {
    test.setTimeout(180_000);
    await auditSite(page, false);
  });
});

test('words and links do not run together', async ({ request }) => {
  const found: string[] = [];
  for (const path of await allPages(request)) {
    const html = (await (await request.get(path)).text()).replace(/<(script|style|svg|pre)\b[\s\S]*?<\/\1>/g, '');
    for (const m of html.matchAll(/[^<>]*[\w,:;.]<(?:a|code|strong)\b[^>]*>\w[^<]*|<\/(?:a|code|strong)>\w[^<]*/g)) found.push(`${path} ${m[0]}`);
  }
  expect(found).toEqual([]);
});
