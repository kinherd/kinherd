// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { site } from '../src/site.config';

// Vitest runs from website/.
describe('home page title', () => {
  it('is short enough for a search result and names macOS in the structured data', () => {
    const seo = readFileSync(join(process.cwd(), 'src/components/Seo.astro'), 'utf8');
    expect(seo).toContain('site.homeTitle');
    const home = (site as { homeTitle?: string }).homeTitle ?? '';
    expect(home.length).toBeGreaterThan(0);
    expect(home.length).toBeLessThanOrEqual(60);
    expect(home.startsWith(site.name)).toBe(true);
    expect(seo).toMatch(/operatingSystem: '[^']*macOS/);
  });
});
