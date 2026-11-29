// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';

// Facts on the product pages that the changelog has moved past: they must not come back.
const pages = ['src/pages/index.astro', 'src/pages/product.astro'].map((p) => [p, readFileSync(p, 'utf8')] as const);

describe('product page claims', () => {
  it.each(pages)('%s does not say phones cannot chat', (_, text) => {
    expect(text).not.toMatch(/no chat models on phones|not on phones yet|Chat needs a Linux or Mac node/i);
  });
  it.each(pages)('%s does not pin an app version in prose (versions live in the changelog)', (_, text) => {
    expect(text).not.toMatch(/Android app \(\d+\.\d+(\.\d+)?\)/);
  });
});
