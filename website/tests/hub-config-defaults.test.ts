// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/. The hub's code default for trust.devKey is off (server/internal/config/config.go).
describe('hub config table', () => {
  it('lists AIGW_TRUST_DEV_KEY with the code default (false)', () => {
    const doc = readFileSync(join(process.cwd(), 'src/content/docs/docs/getting-started/hub.mdx'), 'utf8');
    const row = doc.split('\n').find((l) => l.startsWith('| `AIGW_TRUST_DEV_KEY`'));
    expect(row).toBeDefined();
    expect((row ?? '').split('|')[2]?.trim()).toBe('`false`');
    const code = readFileSync(join(process.cwd(), '../server/internal/config/config.go'), 'utf8');
    expect(code).toMatch(/DevKey\s+bool.*default off/);
  });
});
