#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Import the guides and specs from the repository's docs/, and the README of the client library, into the docs portal, so
// there is one source of truth. Run after editing one of the files in `pages`; the generated pages are committed because
// the Docker build only sees website/.
//
// Private infrastructure details (the owner's host names and LAN addresses) are replaced with placeholders.
import { existsSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const here = import.meta.url; // a name of its own: the tests' bundler rewrites new URL('…', import.meta.url)
const root = new URL('../../docs/', here);
const repoRoot = new URL('../', root);
const out = new URL('../src/content/docs/docs/', here);
const repo = 'https://github.com/kinherd/kinherd';

const pages = [
  { src: 'QUICKSTART.md', dst: 'getting-started/quickstart.md', order: 2, title: 'Quickstart', description: 'Start a hub with Docker Compose, connect one computer and get a first answer from a chat model.' },
  { src: 'PROXY.md', dst: 'api/proxy.md', order: 3, title: 'Proxy for sealed hubs', description: 'kinherd proxy lets ordinary OpenAI apps work with a hub that takes sealed requests only: start it, pin your devices, and what works.' },
  { src: 'NODE_PROTOCOL.md', dst: 'reference/node-protocol.md', title: 'Node protocol', description: 'The WebSocket protocol between model nodes and the hub: frames, close codes, reconnect and the hub side.' },
  { src: 'MODEL_PACKAGE.md', dst: 'reference/model-package.md', title: 'Model package format', description: 'Model package schema 1: manifest fields, preprocessing, accelerator selection and signatures.' },
  { src: 'LLM.md', dst: 'reference/chat-models.md', title: 'Chat models (llama.cpp)', description: 'Chat (GGUF) models on Linux and Mac nodes and on Android phones: llama-server, LoRA adapters, the sandbox, gates and the on-device endpoint.' },
  { src: 'RECIPES.md', dst: 'reference/recipes.md', title: 'Recipes', description: 'Signed device recipes: format, matching, signing, the recipe flow on the node link and chat recipe gates.' },
  { src: 'REVOCATION.md', dst: 'reference/revocation.md', title: 'Revocation lists', description: 'Signed lists that withdraw packages, recipes and keys from every node: format, delivery and what a node does.' },
  { src: '../client/README.md', dst: 'reference/client-library.md', title: 'Client library (Android)', description: 'Run a model from an Android app: on the same phone, on a device nearby, through the hub, or with your own code.' },
  { src: 'RELEASE-KEYS.md', dst: 'reference/release-keys.md', title: 'Release keys', description: 'The keys that sign releases, packages and recipes, their rotation and how to check them.' },
]; // `src` is relative to docs/

// Pages written by hand that end with one section of a repository file, below this line of the page.
const sections = [{ src: 'ACCOUNTS.md', section: 'Export and import', dst: 'getting-started/move-between-hubs.md' }];
const marker = (s) => `<!-- Below: "${s.section}" of docs/${s.src}, imported by pnpm sync:docs. Edit the source. -->\n\n`;

/** The path of a file in the repository; `src` is relative to docs/. */
const inRepo = (src) => new URL(src, root).href.slice(repoRoot.href.length);

/**
 * Where a relative link in a repository file leads on the site: the page made from that file, else the file on GitHub.
 * `from` is the file with the link, relative to docs/.
 */
export function siteLink(target, from = '.') {
  const [, path, hash = ''] = /^([^#]*)(#.*)?$/.exec(target);
  const file = new URL(path, new URL(from, root));
  const page = pages.find((p) => new URL(p.src, root).href === file.href);
  if (page) return `/docs/${page.dst.replace(/\.md$/, '')}/${hash}`;
  if (file.href === new URL('SERVER.md', root).href && !hash) return '/docs/getting-started/hub/';
  if (!existsSync(file)) throw new Error(`link to ${target}, which does not exist`);
  const repoPath = inRepo(file);
  const own = /^website\/src\/content\/docs\/(docs\/.+)\.mdx?$/.exec(repoPath);
  if (own) return `/${own[1]}/${hash}`;
  return `${repo}/${statSync(file).isDirectory() ? 'tree' : 'blob'}/main/${repoPath}${hash}`;
}

/** A repository Markdown file as the site shows it. Pictures become links: the site loads nothing from elsewhere. */
export const toSite = (s, from) =>
  s
    .replace(/hub\.example\.com/g, '<hub-host>')
    .replace(/192\.168\.\d+\.\d+(:\d+)?/g, (_m, port) => `<lan-ip>${port ?? ''}`)
    .replace(/(!?)\[([^\]]+)\]\((?![a-z]+:|\/|#)([^)\s]+)\)/gi, (_m, picture, text, target) => `[${picture && 'Picture: '}${text}](${siteLink(target, from)})`);

export function sectionOf(markdown, title) {
  const from = markdown.indexOf(`## ${title}\n`);
  if (from < 0) throw new Error(`no section "${title}"`);
  const next = markdown.indexOf('\n## ', from);
  return next < 0 ? markdown.slice(from) : markdown.slice(from, next + 1).trimEnd() + '\n';
}

const read = (url) => readFileSync(url, 'utf8');

function generated(p) {
  const body = toSite(read(new URL(p.src, root)), p.src).replace(/^# .*\n+/, ''); // the title comes from front matter
  const order = p.order ? `sidebar:\n  order: ${p.order}\n` : '';
  const note = `<!-- Imported from ${inRepo(p.src)} by pnpm sync:docs. Edit the source. -->\n\n`;
  return `---\ntitle: ${JSON.stringify(p.title)}\ndescription: ${JSON.stringify(p.description)}\n${order}---\n\n${note}${body}`;
}

function withSection(s) {
  const page = read(new URL(s.dst, out));
  const at = page.indexOf(marker(s));
  if (at < 0) throw new Error(`${s.dst} has lost its import line: ${marker(s).trim()}`);
  return page.slice(0, at) + marker(s) + toSite(sectionOf(read(new URL(s.src, root)), s.section), s.src);
}

function main() {
  // `--check` compares instead of writing and exits 1 when a committed page differs from a fresh import.
  const check = process.argv.includes('--check');
  for (const p of [...pages, ...sections]) {
    const src = new URL(p.src, root);
    if (!existsSync(src)) {
      console.error(`sync-docs: ${fileURLToPath(src)} not found; keeping the committed page`);
      continue;
    }
    const dst = new URL(p.dst, out);
    const page = p.section ? withSection(p) : generated(p);
    if (!check) {
      writeFileSync(dst, page);
      console.log(`sync-docs: ${inRepo(p.src)} → ${p.dst}`);
    } else if (!existsSync(dst) || read(dst) !== page) {
      console.error(`sync-docs: ${p.dst} differs from ${inRepo(p.src)}; run pnpm sync:docs`);
      process.exitCode = 1;
    }
  }
}

if (process.argv[1] === fileURLToPath(here)) main();
