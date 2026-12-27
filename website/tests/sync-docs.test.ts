// SPDX-License-Identifier: Apache-2.0

import { spawnSync } from 'node:child_process';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/. The generated reference pages must equal a fresh import of docs/.
describe('generated reference pages', () => {
  it('match the repository docs they are imported from', () => {
    const r = spawnSync(process.execPath, ['scripts/sync-docs.mjs', '--check'], { cwd: process.cwd(), encoding: 'utf8' });
    expect(r.stderr).toBe('');
    expect(r.status).toBe(0);
  });
});
