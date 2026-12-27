// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/. Pairing codes are 8 characters (docs/PAIRING.md); the app must state one rule.
describe('app pairing code copy', () => {
  it('uses the same length in the field helper and in the invalid-code error', () => {
    const xml = readFileSync(join(process.cwd(), '../app/src/main/res/values/strings.xml'), 'utf8');
    const get = (name: string) => new RegExp(`<string name="${name}">([^<]*)</string>`).exec(xml)![1];
    const helper = get('pair_code_helper');
    const error = get('pairing_problem_invalid_code');
    expect(helper).toMatch(/\b8 letters or digits/);
    expect(error).toMatch(/\b8 letters or digits/);
    expect(error).not.toMatch(/4\S32/);
  });
});
