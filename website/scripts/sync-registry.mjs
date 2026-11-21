#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Refresh the build-time registry snapshot from the hub's seed (server/seed/registry.json).
// The snapshot is committed so the website builds without the rest of the repository (Docker context = website/).
import { copyFileSync, existsSync, readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const src = fileURLToPath(new URL('../../server/seed/registry.json', import.meta.url));
const dst = fileURLToPath(new URL('../src/data/registry.snapshot.json', import.meta.url));
if (!existsSync(src)) {
  console.error(`sync-registry: ${src} not found; keeping the committed snapshot`);
  process.exit(0);
}
JSON.parse(readFileSync(src, 'utf8')); // must be valid JSON
copyFileSync(src, dst);
console.log(`sync-registry: ${src} → ${dst}`);
