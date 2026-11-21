#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Serve dist/ like production nginx does (try_files, 404 page, and the generated security headers incl. CSP), so the
// e2e tests catch CSP violations without Docker.  node scripts/serve.mjs [port]
import { createServer } from 'node:http';
import { existsSync, readFileSync, statSync } from 'node:fs';
import { extname, join, normalize } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = fileURLToPath(new URL('../dist/', import.meta.url));
const port = Number(process.argv[2] || process.env.PORT || 4322);
const headers = {};
const conf = fileURLToPath(new URL('../build/security-headers.conf', import.meta.url));
if (existsSync(conf)) {
  for (const m of readFileSync(conf, 'utf8').matchAll(/^add_header ([\w-]+) "(.*)" always;$/gm)) headers[m[1]] = m[2];
}
const types = {
  '.html': 'text/html; charset=utf-8', '.js': 'text/javascript', '.mjs': 'text/javascript', '.css': 'text/css',
  '.json': 'application/json', '.svg': 'image/svg+xml', '.png': 'image/png', '.jpg': 'image/jpeg', '.woff2': 'font/woff2',
  '.woff': 'font/woff', '.wasm': 'application/wasm', '.txt': 'text/plain; charset=utf-8', '.xml': 'application/xml',
  '.onnx': 'application/octet-stream', '.pf_meta': 'application/octet-stream', '.pf_fragment': 'application/octet-stream',
  '.pf_index': 'application/octet-stream',
};
const file = (p) => existsSync(p) && statSync(p).isFile();

createServer((req, res) => {
  const url = new URL(req.url ?? '/', 'http://x');
  let rel = decodeURIComponent(url.pathname);
  if (rel === '/healthz') rel = '/healthz.json';
  const base = normalize(join(root, rel));
  if (!base.startsWith(root.replace(/\/$/, ''))) {
    res.writeHead(400).end();
    return;
  }
  const candidates = [base, join(base, 'index.html'), base + '.html'];
  const hit = candidates.find(file);
  const status = hit ? 200 : 404;
  const path = hit ?? join(root, '404.html');
  res.writeHead(status, { ...headers, 'Content-Type': types[extname(path)] ?? 'application/octet-stream', 'Cache-Control': 'no-store' });
  res.end(readFileSync(path));
}).listen(port, '127.0.0.1', () => console.log(`serving dist/ on http://127.0.0.1:${port}`));
