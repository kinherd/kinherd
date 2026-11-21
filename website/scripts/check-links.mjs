#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Crawl the built site (served like production) and fail on any broken internal link or asset.
//   node scripts/check-links.mjs            internal links only
//   node scripts/check-links.mjs --external also check outbound links
import { spawn } from 'node:child_process';
import { LinkChecker } from 'linkinator';

const port = 4323;
const base = `http://127.0.0.1:${port}/`;
const external = process.argv.includes('--external');
const server = spawn(process.execPath, ['scripts/serve.mjs', String(port)], { stdio: ['ignore', 'pipe', 'inherit'] });
await new Promise((r) => server.stdout.once('data', r));

try {
  const checker = new LinkChecker();
  const res = await checker.check({
    path: base,
    recurse: true,
    concurrency: 16,
    timeout: 15000,
    // The hub is a runtime dependency, not a link: it serves this site and owns these paths on the same origin
    // (server/internal/server/server.go Handler), so they do not exist in dist/. Outbound links only with --external.
    linksToSkip: [
      ...(external ? ['^https://hub\\.example\\.com'] : ['^(?!http://127\\.0\\.0\\.1)']),
      `^${base}(downloads|updates|public|admin|account|v1|openai)(/|$)`,
      `^${base}install\\.sh`,
    ],
  });
  const broken = res.links.filter((l) => l.state === 'BROKEN');
  for (const l of broken) console.error(`BROKEN ${l.status} ${l.url}  (on ${l.parent})`);
  const ok = res.links.filter((l) => l.state === 'OK').length;
  console.log(`check-links: ${ok} ok, ${broken.length} broken, ${res.links.filter((l) => l.state === 'SKIPPED').length} skipped`);
  process.exitCode = broken.length ? 1 : 0;
} finally {
  server.kill();
}
