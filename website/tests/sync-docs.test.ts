// SPDX-License-Identifier: Apache-2.0

import { spawnSync } from 'node:child_process';
import { describe, expect, it } from 'vitest';
import { sectionOf, toSite } from '../scripts/sync-docs.mjs';

// Vitest runs from website/. The generated pages must equal a fresh import of docs/.
describe('generated pages', () => {
  it('match the repository docs they are imported from', () => {
    const r = spawnSync(process.execPath, ['scripts/sync-docs.mjs', '--check'], { cwd: process.cwd(), encoding: 'utf8' });
    expect(r.stderr).toBe('');
    expect(r.status).toBe(0);
  });
});

describe('links of an imported file', () => {
  const github = 'https://github.com/kinherd/kinherd';
  it.each([
    ['a file with a page', '[Recipes](RECIPES.md#signing)', '[Recipes](/docs/reference/recipes/#signing)'],
    ['a page of the site', '[Hub](../website/src/content/docs/docs/getting-started/hub.mdx)', '[Hub](/docs/getting-started/hub/)'],
    ['a file without a page', '[Pairing](PAIRING.md#x)', `[Pairing](${github}/blob/main/docs/PAIRING.md#x)`],
    ['a file outside docs/', '[Node](../node-linux/README.md)', `[Node](${github}/blob/main/node-linux/README.md)`],
    ['a folder', '[Deploy](../deploy)', `[Deploy](${github}/tree/main/deploy)`],
    ['a picture, which is not loaded from elsewhere', '![A table](../README.md)', `[Picture: A table](${github}/blob/main/README.md)`],
    ['an outside address', '[Go](https://go.dev/dl/)', '[Go](https://go.dev/dl/)'],
    ['an anchor', '[below](#signing)', '[below](#signing)'],
  ])('%s', (_name, source, expected) => {
    expect(toSite(source)).toBe(expected);
  });

  it('refuses a link to a file that does not exist', () => {
    expect(() => toSite('[Gone](GONE.md)')).toThrow('GONE.md');
  });
});

it('imports one section of a file', () => {
  expect(sectionOf('# T\n\n## A\n\none\n\n### A1\n\ntwo\n\n## B\n\nthree\n', 'A')).toBe('## A\n\none\n\n### A1\n\ntwo\n');
  expect(() => sectionOf('## A\n', 'B')).toThrow('no section');
});
