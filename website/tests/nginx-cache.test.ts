// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/.
const conf = readFileSync(join(process.cwd(), 'ops/nginx/site.conf'), 'utf8');

const block = (re: RegExp) => {
  const m = re.exec(conf);
  expect(m, `no location block matching ${re}`).not.toBeNull();
  const open = conf.indexOf('{', m!.index);
  return conf.slice(open, conf.indexOf('}', open));
};

describe('nginx cache headers', () => {
  it('the search index is revalidated on every request', () => {
    const b = block(/location\s+(?:\^~\s+)?\/pagefind\/\s*\{/);
    expect(b).toMatch(/Cache-Control "public, max-age=0, must-revalidate"/);
  });

  it('no long-lived location covers /pagefind/', () => {
    const long = [...conf.matchAll(/location\s+~\s+(\S+)\s*\{/g)].filter((m) => /pagefind/.test(m[1] ?? ''));
    expect(long.map((m) => m[1])).toEqual([]);
  });
});
