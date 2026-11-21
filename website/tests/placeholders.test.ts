// SPDX-License-Identifier: Apache-2.0

import { spawnSync } from 'node:child_process';
import { mkdtempSync, mkdirSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/.
const script = join(process.cwd(), 'scripts/check-placeholders.mjs');

function run(files: Record<string, string>, env: Record<string, string> = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'placeholders-'));
  for (const [p, body] of Object.entries(files)) {
    mkdirSync(join(dir, p, '..'), { recursive: true });
    writeFileSync(join(dir, p), body);
  }
  const { SITE_ALLOW_PLACEHOLDERS: _drop, ...base } = process.env;
  const r = spawnSync(process.execPath, [script, dir], { env: { ...base, GITHUB_ACTIONS: '', ...env }, encoding: 'utf8' });
  return { code: r.status, out: r.stdout + r.stderr };
}

describe('check-placeholders', () => {
  it('fails on the placeholder domain and bracket placeholders', () => {
    const r = run({
      'index.html': '<footer>© 2026 [Company name, to be decided]. Mail hello@gateway.example.com</footer>',
      'legal/privacy/index.html': '<p>Acme, [address], ("we")</p><p>Governing law: [to be decided].</p>',
      'sitemap-0.xml': '<loc>https://gateway.example.com/</loc>',
    });
    expect(r.code).toBe(1);
    expect(r.out).toContain('[Company name, to be decided]');
    expect(r.out).toContain('[address]');
    expect(r.out).toContain('[to be decided]');
    expect(r.out).toContain('gateway.example.com (2 files');
  });

  it('passes clean output, example hosts inside code samples and the e-mail field hint', () => {
    const r = run({
      'index.html': '<p>© 2026 Acme Ltd.</p><input placeholder="name@example.com"><pre>curl https://hub.example.com/v1</pre><code>[x]</code>',
      'robots.txt': 'Sitemap: https://acme.dev/sitemap-index.xml',
    });
    expect(r.out).toContain('no placeholders');
    expect(r.code).toBe(0);
  });

  it('only warns with SITE_ALLOW_PLACEHOLDERS=1 (preview builds)', () => {
    const r = run({ 'index.html': '<p>[Company name, to be decided]</p>' }, { SITE_ALLOW_PLACEHOLDERS: '1' });
    expect(r.code).toBe(0);
    expect(r.out).toMatch(/allowed because SITE_ALLOW_PLACEHOLDERS=1/);
  });
});
