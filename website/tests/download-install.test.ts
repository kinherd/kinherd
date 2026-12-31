// SPDX-License-Identifier: Apache-2.0

import { spawnSync } from 'node:child_process';
import { readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/.
const root = process.cwd();
const read = (p: string) => readFileSync(join(root, p), 'utf8');
const installer = '../node-linux/install/install.sh';
const releaseKey = /^BUILTIN_PUBLISHER_KEYS='([^']+)'/m.exec(read(installer))![1]!;

const pages = readdirSync(join(root, 'src'), { recursive: true, encoding: 'utf8' })
  .filter((f) => /\.(astro|tsx?|mdx?)$/.test(f))
  .map((f) => `src/${f}`);
const lines = [...pages, '../docs/QUICKSTART.md'].flatMap((file) =>
  read(file)
    .split('\n')
    .filter((l) => /install\.sh \| sh/.test(l) && /releases\/latest|githubusercontent/.test(l))
    .map((line) => ({ file, line: line.trim() })),
);

describe('install lines that fetch from GitHub', () => {
  it('are on the download page and in the docs', () => {
    expect(new Set(lines.map((l) => l.file))).toEqual(new Set(['src/pages/download.astro', 'src/content/docs/docs/getting-started/nodes.mdx']));
  });

  it.each(lines)('$file: carries the release key, so naming your own key does not drop it', ({ line }) => {
    const extra = [...line.matchAll(/--publisher-key ([^\s`]+)/g)].map((m) => m[1]).join(' ');
    const ids = [...line.matchAll(/--publisher ([^\s`]+)/g)].map((m) => m[1]).join(' ');
    expect(ids).not.toBe('');
    // the installer's own rule for which keys may sign the release
    const r = spawnSync('sh', ['-c', '. "$1"; trusted_keys "$2" "" "$BUILTIN_PUBLISHER_KEYS" "$3"', 'sh', installer, extra, ids], {
      cwd: root,
      encoding: 'utf8',
      env: { ...process.env, AIGW_INSTALL_LIB: '1' },
    });
    expect(r.stderr).toBe('');
    expect(r.stdout.trim().split(/\s+/)).toContain(releaseKey);
  });

  it.each(lines)('$file: can be pasted, with no <placeholder> the shell reads as a redirect', ({ line }) => {
    expect(line).not.toMatch(/<[A-Za-z ]+>/);
  });
});

it('no page tells anyone to skip the signature check', () => {
  const bad = pages.filter((f) => f.startsWith('src/pages') || /docs\/(getting-started|concepts|api|troubleshooting)/.test(f)).filter((f) => read(f).includes('--allow-unsigned'));
  expect(bad).toEqual([]);
  expect(read('../docs/QUICKSTART.md')).not.toContain('--allow-unsigned');
});
