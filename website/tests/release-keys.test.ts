// SPDX-License-Identifier: Apache-2.0

import { createHash } from 'node:crypto';
import { existsSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/. The built-in publisher key lives in server/seed/keys; the key id is the first 8 bytes of
// the SHA-256 of the raw public key. Every hand-typed copy must agree with it.
const repo = join(process.cwd(), '..');
const pubFile = join(repo, 'server/seed/keys/kinherd-release.pub');
const read = (p: string) => readFileSync(join(process.cwd(), p), 'utf8');

describe.skipIf(!existsSync(pubFile))('release key copies agree with the built-in key', () => {
  const b64 = readFileSync(pubFile, 'utf8').trim();
  const keyId = createHash('sha256').update(Buffer.from(b64, 'base64')).digest('hex').slice(0, 16);

  it('the release-keys page shows the key id and public key, and the installer has the same', () => {
    const page = read('src/pages/security/release-keys.astro');
    expect(page).toContain(keyId);
    expect(page).toContain(b64);
    expect(readFileSync(join(repo, 'node-linux/install/install.sh'), 'utf8')).toContain(`${keyId}=${b64}`);
  });

  it('a key id typed on the download page is the built-in one', () => {
    for (const [id] of read('src/pages/download.astro').matchAll(/\b[0-9a-f]{16}\b/g)) expect(id).toBe(keyId);
  });

  it('the command on the release-keys page is one the kinherd program has', () => {
    const page = read('src/pages/security/release-keys.astro');
    expect(page).toContain(`kinherd release verify-sums -release node-vX.Y.Z -pub ${b64} `);
    const cli = readFileSync(join(repo, 'server/cmd/kinherd/release.go'), 'utf8');
    for (const part of ['case "verify-sums"', '"pub", "trusted public key file or base64 key', 'fs.String("release"']) expect(cli).toContain(part);
  });

  it('docs/RELEASE-KEYS.md and docs/UPDATES.md name the key id', () => {
    expect(readFileSync(join(repo, 'docs/RELEASE-KEYS.md'), 'utf8')).toContain(`\`${keyId}\``);
    expect(readFileSync(join(repo, 'docs/UPDATES.md'), 'utf8')).toContain(`\`${keyId}\``);
  });

  it('the APK certificate digest is the same on the page and in docs/RELEASE-KEYS.md', () => {
    const digest = /Certificate SHA-256 \| `([0-9a-f]{64})`/.exec(readFileSync(join(repo, 'docs/RELEASE-KEYS.md'), 'utf8'))?.[1];
    expect(digest).toBeDefined();
    expect(read('src/pages/security/release-keys.astro')).toContain(digest!);
  });
});
