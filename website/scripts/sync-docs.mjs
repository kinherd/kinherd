#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Import the protocol and package specs from the repository's docs/ into the docs portal, so there is one source of
// truth. Run after editing docs/NODE_PROTOCOL.md or docs/MODEL_PACKAGE.md; the generated pages are committed because
// the Docker build only sees website/.
//
// Private infrastructure details (the owner's host names and LAN addresses) are replaced with placeholders.
import { existsSync, readFileSync, writeFileSync } from 'node:fs';

// `--check` compares instead of writing and exits 1 when a committed page differs from a fresh import.
const check = process.argv.includes('--check');
let drift = 0;
import { fileURLToPath } from 'node:url';

const root = new URL('../../docs/', import.meta.url);
const out = new URL('../src/content/docs/docs/reference/', import.meta.url);

const pages = [
  { src: 'NODE_PROTOCOL.md', dst: 'node-protocol.md', title: 'Node protocol', description: 'The WebSocket protocol between model nodes and the hub: frames, close codes, reconnect and the hub side.' },
  { src: 'MODEL_PACKAGE.md', dst: 'model-package.md', title: 'Model package format', description: 'Model package schema 1: manifest fields, preprocessing, accelerator selection and signatures.' },
  { src: 'LLM.md', dst: 'chat-models.md', title: 'Chat models (llama.cpp)', description: 'Chat (GGUF) models on Linux and Mac nodes and on Android phones: llama-server, LoRA adapters, the sandbox, gates and the on-device endpoint.' },
  { src: 'RECIPES.md', dst: 'recipes.md', title: 'Recipes', description: 'Signed device recipes: format, matching, signing, the recipe flow on the node link and chat recipe gates.' },
  { src: 'REVOCATION.md', dst: 'revocation.md', title: 'Revocation lists', description: 'Signed lists that withdraw packages, recipes and keys from every node: format, delivery and what a node does.' },
  { src: 'RELEASE-KEYS.md', dst: 'release-keys.md', title: 'Release keys', description: 'The keys that sign releases, packages and recipes, their rotation and how to check them.' },
];

const scrub = (s) =>
  s
    .replace(/hub\.example\.com/g, '<hub-host>')
    .replace(/192\.168\.\d+\.\d+(:\d+)?/g, (_m, port) => `<lan-ip>${port ?? ''}`)
    .replace(/\[SERVER\.md\]\(SERVER\.md\)/g, '[Run a hub](/docs/getting-started/hub/)')
    .replace(/\[NODE_PROTOCOL\.md\]\(NODE_PROTOCOL\.md\)/g, '[Node protocol](/docs/reference/node-protocol/)')
    .replace(/\[MODEL_PACKAGE\.md\]\(MODEL_PACKAGE\.md\)/g, '[Model package format](/docs/reference/model-package/)')
    .replace(/\]\(LLM\.md(#[^)\s]*)?\)/g, (_m, h) => `](/docs/reference/chat-models/${h ?? ''})`)
    .replace(/\]\(RECIPES\.md(#[^)\s]*)?\)/g, (_m, h) => `](/docs/reference/recipes/${h ?? ''})`)
    .replace(/\]\(REVOCATION\.md(#[^)\s]*)?\)/g, (_m, h) => `](/docs/reference/revocation/${h ?? ''})`)
    .replace(/\]\(MODEL_PACKAGE\.md(#[^)\s]*)\)/g, (_m, h) => `](/docs/reference/model-package/${h})`)
    .replace(/\]\(NODE_PROTOCOL\.md(#[^)\s]*)\)/g, (_m, h) => `](/docs/reference/node-protocol/${h})`)
    .replace(/\(README \*API\*\)/g, '([native API](/docs/api/native/))')
    .replace(/see README, \*Build variants\*/g, 'see [Phone and TV nodes](/docs/getting-started/nodes/#build-flavors)')
    // any other relative link to a repository Markdown file has no page on the site: keep the text, drop the link
    .replace(/\[([^\]]+)\]\((?![a-z]+:|\/|#)[^)\s]*\.md(#[^)\s]*)?\)/gi, '$1')
    // and a relative link to any other repository file (a key, a script): keep the text, which names the path
    .replace(/\[([^\]]+)\]\((?![a-z]+:|\/|#)[^)\s]+\)/g, '$1');

for (const p of pages) {
  const src = new URL(p.src, root);
  if (!existsSync(src)) {
    console.error(`sync-docs: ${fileURLToPath(src)} not found; keeping the committed page`);
    continue;
  }
  const body = scrub(readFileSync(src, 'utf8')).replace(/^# .*\n+/, ''); // the title comes from front matter
  const fm = `---\ntitle: ${JSON.stringify(p.title)}\ndescription: ${JSON.stringify(p.description)}\n---\n\n:::note[Generated page]\nImported from \`docs/${p.src}\` in the repository by \`pnpm sync:docs\`. Edit the source, not this page.\n:::\n\n`;
  const dst = new URL(p.dst, out);
  if (check) {
    if (!existsSync(dst) || readFileSync(dst, 'utf8') !== fm + body) {
      console.error(`sync-docs: reference/${p.dst} differs from docs/${p.src}; run pnpm sync:docs`);
      drift++;
    }
    continue;
  }
  writeFileSync(dst, fm + body);
  console.log(`sync-docs: docs/${p.src} → reference/${p.dst}`);
}
if (drift) process.exit(1);
