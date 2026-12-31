#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Check the built site (served like production) and the addresses written in the sources, code blocks included.
//   node scripts/check-links.mjs            offline: internal links, their anchors, and addresses of this repository
//                                           and this site against the checkout and dist/
//   node scripts/check-links.mjs --external also ask every other address once, one per second
import { spawn } from 'node:child_process';
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const here = import.meta.url; // a name of its own: the tests' bundler rewrites new URL('…', import.meta.url)
const website = new URL('../', here);
const repoRoot = new URL('../', website);
const repoFile = /^https:\/\/github\.com\/kinherd\/kinherd\/(?:blob|tree)\/main\/([^#?]+)(?:#(.+))?$/;
const ownSite = /^https:\/\/kinherd\.dev(\/[^#?]*)?/;

/** The complete http(s) addresses in a text; one with a placeholder ($TAG, <hub-host>, …) is not an address. */
export function addressesIn(text) {
  const found = [...text.matchAll(/https?:\/\/(?:(?!<\/)[^\s"'`()[\]|\\>])+/g)].map((m) => m[0].replace(/[.,;:!]+$/, ''));
  return [...new Set(found.filter((u) => !/[$<{…*]|&lt;/.test(u) && URL.canParse(u)))];
}

/** Hosts nobody can ask: this computer, addresses in a home network, made-up names, and the base address of an API. */
const notPublic = (host) => !host.includes('.') || /^\d|(^|\.)example(\.|$)|^api\./.test(host);

const slug = (heading) => heading.trim().toLowerCase().replace(/[^\p{L}\p{N}\s_-]/gu, '').replace(/\s/g, '-');

/** Why an address of this repository or this site leads nowhere, or null. Other addresses are not judged here. */
export function deadOwnAddress(url, exists = existsSync, read = (f) => readFileSync(f, 'utf8')) {
  const file = repoFile.exec(url);
  if (file) {
    const path = new URL(file[1], repoRoot);
    if (!exists(path)) return 'no such file in the repository';
    if (!file[2] || !file[1].endsWith('.md')) return null;
    const headings = [...read(path).matchAll(/^#+ (.+)$/gm)].map((m) => slug(m[1]));
    return headings.includes(file[2]) || read(path).includes(`id="${file[2]}"`) ? null : 'no such heading in the file';
  }
  const page = ownSite.exec(url);
  if (page) {
    const path = new URL(`dist${page[1] ?? '/'}`, website);
    return exists(path) || exists(new URL(`${path.href}.html`)) ? null : 'no such page on the site';
  }
  return null;
}

function sources() {
  const src = readdirSync(new URL('src/', website), { recursive: true })
    .filter((f) => /\.(astro|tsx?|mdx?)$/.test(f))
    .map((f) => new URL(`src/${f}`, website));
  const docs = readdirSync(new URL('docs/', repoRoot)).filter((f) => f.endsWith('.md')).map((f) => new URL(`docs/${f}`, repoRoot));
  return [...src, ...docs, new URL('README.md', repoRoot), new URL('node-linux/README.md', repoRoot)].filter((f) => existsSync(f));
}

async function crawl() {
  const { LinkChecker } = await import('linkinator');
  const port = 4323;
  const base = `http://127.0.0.1:${port}/`;
  const server = spawn(process.execPath, ['scripts/serve.mjs', String(port)], { cwd: fileURLToPath(website), stdio: ['ignore', 'pipe', 'inherit'] });
  await new Promise((r) => server.stdout.once('data', r));
  try {
    const res = await new LinkChecker().check({
      path: base,
      recurse: true,
      checkFragments: true,
      concurrency: 16,
      timeout: 15000,
      // The hub is a runtime dependency, not a link: it serves this site and owns these paths on the same origin
      // (server/internal/server/server.go Handler), so they do not exist in dist/.
      linksToSkip: ['^(?!http://127\\.0\\.0\\.1)', `^${base}(downloads|updates|public|admin|account|v1|openai)(/|$)`, `^${base}install\\.sh`],
    });
    return res.links;
  } finally {
    server.kill();
  }
}

/** Ask each address once, a second apart, and leave a host alone after its first 403 or 429. */
async function deadElsewhere(addresses) {
  const dead = [];
  const closed = new Set();
  for (const [url, file] of addresses) {
    const { host } = new URL(url);
    if (closed.has(host)) continue;
    let status;
    try {
      status = (await fetch(url, { method: 'HEAD', redirect: 'manual', signal: AbortSignal.timeout(15000) })).status;
    } catch (e) {
      status = e.cause?.code ?? e.name;
    }
    const there = status < 400 || status === 405; // 405: the page is there, but not for HEAD
    if (status === 403 || status === 429) {
      closed.add(host);
      console.log(`check-links: ${host} answered ${status}; its other addresses were not asked`);
    } else if (!there) dead.push(`BROKEN ${status} ${url}  (in ${file})`);
    await new Promise((r) => setTimeout(r, 1000));
  }
  return dead;
}

async function main() {
  const links = await crawl();
  const dead = links.filter((l) => l.state === 'BROKEN').map((l) => `BROKEN ${l.status} ${l.url}  (on ${l.parent})`);
  const elsewhere = new Map();
  const own = new Set();
  for (const source of sources()) {
    const name = source.href.slice(repoRoot.href.length);
    for (const url of addressesIn(readFileSync(source, 'utf8'))) {
      if (repoFile.test(url) || ownSite.test(url)) {
        own.add(url);
        const why = deadOwnAddress(url);
        if (why) dead.push(`BROKEN ${url}  (in ${name}): ${why}`);
      } else if (!notPublic(new URL(url).hostname)) elsewhere.set(url, name);
    }
  }
  if (process.argv.includes('--external')) dead.push(...(await deadElsewhere(elsewhere)));
  for (const line of dead) console.error(line);
  console.log(`check-links: ${links.filter((l) => l.state === 'OK').length} links ok, ${own.size} own addresses in the sources, ${dead.length} broken`);
  process.exitCode = dead.length ? 1 : 0;
}

if (process.argv[1] === fileURLToPath(here)) await main();
