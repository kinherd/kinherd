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

// server/docker-compose.yml keeps port 8080 to the hub's own computer, unless .env says otherwise. Both pages say that,
// and how to open it.
describe('port 8080 with the Compose file of the quickstart', () => {
  const read = (p: string) => readFileSync(join(process.cwd(), p), 'utf8');

  it('answers only on the hub\'s own computer', () => {
    const compose = read('../server/docker-compose.yml');
    expect(compose).toMatch(/^\s+network_mode: host$/m);
    expect(compose).toMatch(/^\s+AIGW_LISTEN: \$\{AIGW_LISTEN:-127\.0\.0\.1:8080\}$/m);
    expect(read('../server/.env.example')).toMatch(/^#AIGW_LISTEN=:8080$/m);
  });

  it.each(['src/content/docs/docs/getting-started/hub.mdx', '../docs/QUICKSTART.md'])('%s says so', (page) => {
    const text = read(page).replace(/\s+/g, ' ');
    expect(text).toMatch(/port 8080 (?:answers only on the hub's own|on this) computer/);
    expect(text).not.toContain('open to your whole network');
  });

  it('the page about running a hub says how to open it', () => {
    expect(read('src/content/docs/docs/getting-started/hub.mdx')).toContain('set `AIGW_LISTEN=:8080` in `server/.env`');
  });
});
