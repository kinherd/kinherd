// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/.
const read = (p: string) => readFileSync(join(process.cwd(), p), 'utf8');

describe('download page install command', () => {
  it('can be pasted as is: a real key id, not a <placeholder> the shell reads as a redirect', () => {
    const page = read('src/pages/download.astro');
    const line = page.split('\n').find((l) => l.includes('install.sh | sh'));
    expect(line).toBeDefined();
    expect(line).not.toMatch(/<[A-Za-z]+>/);
    const keyId = /--publisher ([0-9a-f]{16})/.exec(line!)?.[1];
    expect(keyId).toBeDefined();
    expect(read('src/pages/security/release-keys.astro')).toContain(keyId!);
  });
});
