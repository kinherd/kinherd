#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Build guard: fail when the built site still contains brand/domain/legal placeholders.
//
// Scans dist/**/*.{html,xml,txt,webmanifest} for
//   - the placeholder domain: gateway.example.com, or any other *example.com/org/net host
//   - bracket placeholders: "[Company name, to be decided]", "[to be decided]", "[address]", "[TBD]", …
// The values come from src/site.config.ts (PUBLIC_* env vars override them), so fixing one there fixes every page.
//
// SITE_ALLOW_PLACEHOLDERS=1 turns the failures into warnings, for preview builds (CI verify, local runs) while the
// brand is not decided. A production image (Dockerfile) builds without it and so refuses to build with placeholders.
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative, extname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = fileURLToPath(new URL('..', import.meta.url));
const dist = resolve(root, process.argv[2] ?? 'dist');
const allow = process.env.SITE_ALLOW_PLACEHOLDERS === '1';
const exts = new Set(['.html', '.xml', '.txt', '.webmanifest']);

/** Example addresses that are meant as examples (form placeholders, validation hints), not as our own domain. */
const EXEMPT = [/\bname@example\.com\b/g];

const RULES = [
  { name: 'placeholder domain', re: /\b(?:[a-z0-9-]+\.)*example\.(?:com|org|net)\b/gi },
  { name: 'bracket placeholder', re: /\[[^\]\n<>]{0,80}?\b(?:to be decided|tbd|tbc|address|company name|placeholder|todo)\b[^\]\n<>]{0,80}\]/gi },
];

function walk(dir) {
  return readdirSync(dir).flatMap((f) => {
    const p = join(dir, f);
    return statSync(p).isDirectory() ? walk(p) : [p];
  });
}

/** Docs pages show example hosts in code samples on purpose: skip <pre>/<code> blocks. */
function visibleText(src, ext) {
  let s = src;
  if (ext === '.html') s = s.replace(/<pre\b[\s\S]*?<\/pre>/gi, ' ').replace(/<code\b[\s\S]*?<\/code>/gi, ' ');
  for (const re of EXEMPT) s = s.replace(re, ' ');
  return s;
}

const hits = new Map(); // "rule: match" -> Set(files)
let scanned = 0;
for (const f of walk(dist)) {
  const ext = extname(f);
  if (!exts.has(ext)) continue;
  scanned++;
  const text = visibleText(readFileSync(f, 'utf8'), ext);
  for (const { name, re } of RULES) {
    for (const m of text.matchAll(re)) {
      const key = `${name}: ${m[0]}`;
      if (!hits.has(key)) hits.set(key, new Set());
      hits.get(key).add(relative(dist, f));
    }
  }
}

if (hits.size === 0) {
  console.log(`check-placeholders: ${scanned} files, no placeholders`);
  process.exit(0);
}
const level = allow ? 'warning' : 'error';
const gha = process.env.GITHUB_ACTIONS === 'true';
for (const [key, files] of [...hits].sort()) {
  const list = [...files].sort();
  const where = `${list.slice(0, 3).join(', ')}${list.length > 3 ? ` and ${list.length - 3} more` : ''}`;
  console[allow ? 'warn' : 'error'](`${gha ? `::${level}::` : `${level}: `}${key} (${list.length} files: ${where})`);
}
const fix = 'Set the brand/domain/legal values in src/site.config.ts (or the PUBLIC_* env vars).';
if (allow) {
  console.warn(`check-placeholders: ${hits.size} placeholder(s) left; allowed because SITE_ALLOW_PLACEHOLDERS=1 (preview build). ${fix}`);
} else {
  console.error(`check-placeholders: ${hits.size} placeholder(s) in the build output. ${fix} For a preview build set SITE_ALLOW_PLACEHOLDERS=1.`);
  process.exit(1);
}
