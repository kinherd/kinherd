// SPDX-License-Identifier: Apache-2.0

import { existsSync, readFileSync, readdirSync, statSync, type PathLike } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { cloudLink, footerNav, mainNav } from '../src/lib/nav';
import { addressesIn, deadOwnAddress } from '../scripts/check-links.mjs';

// Vitest runs from website/.
const root = process.cwd();

function walk(dir: string, ext: RegExp, out: string[] = []): string[] {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) walk(p, ext, out);
    else if (ext.test(name)) out.push(p);
  }
  return out;
}

const removed = /^\/(pricing|waitlist)(\/|$|\?|#)/;
const hrefs = (html: string) => [...html.matchAll(/href=["']([^"']+)["']/g)].map((m) => m[1] as string);
const cloudHost = new URL(cloudLink.href).hostname;
const isCloud = (h: string) => {
  try {
    return new URL(h).hostname === cloudHost;
  } catch {
    return false;
  }
};

describe('open-source site: no sales pages', () => {
  it('the navigation does not list pricing or the waitlist', () => {
    const all = [...mainNav, ...footerNav.flatMap((c) => c.links)];
    expect(all.filter((l) => removed.test(l.href))).toEqual([]);
  });

  it('no source file links to /pricing or /waitlist', () => {
    const files = [...walk(join(root, 'src'), /\.(astro|tsx?|mdx?)$/), ...walk(join(root, 'e2e'), /\.ts$/)];
    const bad = files.filter((f) => /["'(`]\/(pricing|waitlist)\/?[^"'`)]*["'`)]/.test(readFileSync(f, 'utf8')));
    expect(bad.map((f) => f.slice(root.length))).toEqual([]);
  });

  it('the Kinherd Cloud link points at kinherd.com', () => {
    expect(cloudLink.href).toBe('https://kinherd.com');
  });

  const dist = join(root, 'dist');
  // The dist-level check needs a build. Locally it is skipped without one; with CI_REQUIRE_DIST=1 a missing dist is a
  // failure instead of a skip. The job that builds the site runs: CI_REQUIRE_DIST=1 pnpm exec vitest run tests/links.test.ts
  it.skipIf(!existsSync(dist) && !process.env.CI_REQUIRE_DIST)('built pages never link to the removed pages, and show the cloud link only where it belongs', () => {
    const pages = walk(dist, /\.html$/);
    expect(pages.length).toBeGreaterThan(10);
    const linksRemoved: string[] = [];
    const tooMany: string[] = [];
    for (const f of pages) {
      const html = readFileSync(f, 'utf8');
      const h = hrefs(html);
      if (h.some((x) => removed.test(x))) linksRemoved.push(f.slice(dist.length));
      // Once in the header, once in the footer, and on the home page once in the first screen.
      const places = [/<header\b[\s\S]*?<\/header>/g, /<footer\b[\s\S]*?<\/footer>/g];
      if (f === join(dist, 'index.html')) places.push(/<main\b[\s\S]*?<\/section>/g);
      const inPlace = places.filter((p) => hrefs((html.match(p) ?? []).join('')).some(isCloud)).length;
      if (h.filter(isCloud).length > inPlace) tooMany.push(f.slice(dist.length));
    }
    expect(linksRemoved).toEqual([]);
    expect(tooMany).toEqual([]);
    expect(existsSync(join(dist, 'pricing'))).toBe(false);
    expect(existsSync(join(dist, 'waitlist'))).toBe(false);
  });
});

describe('link check of the sources', () => {
  it('finds complete addresses, in code blocks too, and leaves out placeholders', () => {
    const text = 'See (https://a.dev/x#y).\n```sh\ncurl -L https://b.dev/f.gguf -o f\ncurl https://b.dev/$TAG/f https://<hub-host>/v1 https://c.dev/…\n```\n<a href="https://d.dev/">d</a>';
    expect(addressesIn(text)).toEqual(['https://a.dev/x#y', 'https://b.dev/f.gguf', 'https://d.dev/']);
  });

  it.each([
    ['blob/main/docs/SERVER.md#backup-and-restore', null],
    ['blob/main/docs/SERVER.md#no-such-heading', 'no such heading in the file'],
    ['blob/main/docs/GONE.md', 'no such file in the repository'],
    ['tree/main/deploy', null],
    ['releases', null],
  ])('checks %s against the checkout', (path, problem) => {
    expect(deadOwnAddress(`https://github.com/kinherd/kinherd/${path}`)).toBe(problem);
  });

  it('checks addresses of this site against the built pages', () => {
    const built = (path: PathLike) => String(path).endsWith('/dist/docs/');
    expect(deadOwnAddress('https://kinherd.dev/docs/', built)).toBe(null);
    expect(deadOwnAddress('https://kinherd.dev/gone/', built)).toBe('no such page on the site');
  });
});
