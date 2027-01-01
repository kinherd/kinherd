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

// server/docker-compose.yml names no listen address, so the image's default counts: every network interface. When the
// Compose file limits the port itself, this fails and both pages have to say how to open it instead.
describe('port 8080 with the Compose file of the quickstart', () => {
  const read = (p: string) => readFileSync(join(process.cwd(), p), 'utf8');

  it('is open to the network', () => {
    const compose = read('../server/docker-compose.yml');
    expect(compose).toMatch(/^\s+network_mode: host$/m);
    expect(compose).not.toMatch(/AIGW_LISTEN|env_file/);
    expect(read('../server/Dockerfile')).toMatch(/^ENV .*AIGW_LISTEN=:8080$/m);
  });

  it.each(['src/content/docs/docs/getting-started/hub.mdx', '../docs/QUICKSTART.md'])('%s says so', (page) => {
    const text = read(page).replace(/\s+/g, ' ');
    expect(text).toContain('port 8080 is open to your whole network');
    expect(text).not.toContain('AIGW_LISTEN=:8080');
  });
});
