#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Download the live demo's classifier into public/models/ once, pinned by URL and SHA-256 (never committed).
// The model and its licence are described in src/data/sandbox-model.json and public/models/README.md.
import { createHash } from 'node:crypto';
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const meta = JSON.parse(readFileSync(new URL('../src/data/sandbox-model.json', import.meta.url), 'utf8'));
const dir = fileURLToPath(new URL('../public/models/', import.meta.url));
const dst = dir + meta.file;
const sha = (b) => createHash('sha256').update(b).digest('hex');

if (process.env.SKIP_MODEL_DOWNLOAD === '1') {
  console.log('fetch-model: SKIP_MODEL_DOWNLOAD=1, skipping');
  process.exit(0);
}
if (existsSync(dst) && sha(readFileSync(dst)) === meta.sha256) {
  console.log(`fetch-model: ${meta.file} present and verified`);
  process.exit(0);
}
mkdirSync(dir, { recursive: true });
console.log(`fetch-model: downloading ${meta.url}`);
const res = await fetch(meta.url, { redirect: 'follow' });
if (!res.ok) throw new Error(`fetch-model: HTTP ${res.status}`);
const buf = Buffer.from(await res.arrayBuffer());
const got = sha(buf);
if (got !== meta.sha256) throw new Error(`fetch-model: SHA-256 mismatch: expected ${meta.sha256}, got ${got}`);
writeFileSync(dst, buf);
console.log(`fetch-model: ${meta.file} (${buf.length} bytes) verified`);
