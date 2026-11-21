#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Import the protocol and package specs from the repository's docs/ into the docs portal, so there is one source of
// truth. Run after editing docs/NODE_PROTOCOL.md or docs/MODEL_PACKAGE.md; the generated pages are committed because
// the Docker build only sees website/.
//
// Private infrastructure details (the owner's host names and LAN addresses) are replaced with placeholders.
import { existsSync, readFileSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const root = new URL('../../docs/', import.meta.url);
const out = new URL('../src/content/docs/docs/reference/', import.meta.url);

const pages = [
  { src: 'NODE_PROTOCOL.md', dst: 'node-protocol.md', title: 'Node protocol', description: 'The WebSocket protocol between model nodes and the hub: frames, close codes, reconnect and the hub side.' },
  { src: 'MODEL_PACKAGE.md', dst: 'model-package.md', title: 'Model package format', description: 'Model package schema 1: manifest fields, preprocessing, accelerator selection and signatures.' },
];

const scrub = (s) =>
  s
    .replace(/hub\.example\.com/g, '<hub-host>')
    .replace(/192\.168\.\d+\.\d+(:\d+)?/g, (_m, port) => `<lan-ip>${port ?? ''}`)
    .replace(/\[SERVER\.md\]\(SERVER\.md\)/g, '[Run a hub](/docs/getting-started/hub/)')
    .replace(/\[NODE_PROTOCOL\.md\]\(NODE_PROTOCOL\.md\)/g, '[Node protocol](/docs/reference/node-protocol/)')
    .replace(/\[MODEL_PACKAGE\.md\]\(MODEL_PACKAGE\.md\)/g, '[Model package format](/docs/reference/model-package/)')
    .replace(/\(README \*API\*\)/g, '([native API](/docs/api/native/))')
    .replace(/see README, \*Build variants\*/g, 'see [Phone and TV nodes](/docs/getting-started/nodes/#build-flavors)')
    // any other relative link to a repository Markdown file has no page on the site: keep the text, drop the link
    .replace(/\[([^\]]+)\]\((?![a-z]+:|\/|#)[^)\s]*\.md(#[^)\s]*)?\)/gi, '$1');

for (const p of pages) {
  const src = new URL(p.src, root);
  if (!existsSync(src)) {
    console.error(`sync-docs: ${fileURLToPath(src)} not found; keeping the committed page`);
    continue;
  }
  const body = scrub(readFileSync(src, 'utf8')).replace(/^# .*\n+/, ''); // the title comes from front matter
  const fm = `---\ntitle: ${JSON.stringify(p.title)}\ndescription: ${JSON.stringify(p.description)}\n---\n\n:::note[Generated page]\nImported from \`docs/${p.src}\` in the repository by \`pnpm sync:docs\`. Edit the source, not this page.\n:::\n\n`;
  writeFileSync(new URL(p.dst, out), fm + body);
  console.log(`sync-docs: docs/${p.src} → reference/${p.dst}`);
}
