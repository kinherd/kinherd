// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/. The repository is public: no doc may say it is private.
describe('docs about the repository', () => {
  it.each(['../docs/QUICKSTART.md', '../node-linux/README.md'])('%s does not call the repository private', (p) => {
    const text = readFileSync(join(process.cwd(), p), 'utf8');
    expect(text).not.toMatch(/repository is private/i);
    expect(text).not.toMatch(/while the repository is private/i);
  });
});
