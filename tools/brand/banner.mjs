// Renders the Android TV / Google TV launcher banner (320x180 px, xhdpi) from app/src/main/res/values/brand.xml,
// so a rebrand only edits brand.xml and re-runs:  node tools/brand/banner.mjs
// Needs `sharp` (resolved from website/node_modules, or install it anywhere on NODE_PATH).
import { readFileSync, mkdirSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
const require = createRequire(join(root, 'website', 'package.json'));
const sharp = require('sharp');
const res = join(root, 'app', 'src', 'main', 'res');
const brand = readFileSync(join(res, 'values', 'brand.xml'), 'utf8');
const pick = (re) => { const m = brand.match(re); if (!m) throw new Error('brand.xml: missing ' + re); return m[1]; };
const name = pick(/<string name="brand_name"[^>]*>([^<]+)<\/string>/);
const bg = pick(/<color name="brand_icon_background">([^<]+)<\/color>/);
const fg = pick(/<color name="brand_icon_foreground">([^<]+)<\/color>/);
const accent = pick(/<color name="brand_dark_tertiary">([^<]+)<\/color>/);
const mark = readFileSync(join(res, 'drawable', 'ic_hub.xml'), 'utf8').match(/pathData="([^"]+)"/)[1];
const esc = (s) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;');

// Two lines when the name is long ("IoT AI" / "Gateway"), one otherwise.
const words = name.split(' ');
const lines = name.length > 12 && words.length > 1
  ? [words.slice(0, Math.ceil(words.length / 2)).join(' '), words.slice(Math.ceil(words.length / 2)).join(' ')] : [name];
const size = lines.length > 1 ? 30 : 34;
const text = lines.map((l, i) => `<text x="128" y="${92 - (lines.length - 1) * 17 + i * 36 + size / 3}" font-family="Roboto, Helvetica Neue, Arial, sans-serif"
  font-size="${size}" font-weight="700" fill="${fg}">${esc(l)}</text>`).join('\n');
const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="320" height="180" viewBox="0 0 320 180">
  <defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="${bg}"/><stop offset="1" stop-color="${bg}" stop-opacity="0.78"/></linearGradient></defs>
  <rect width="320" height="180" fill="${bg}"/><rect width="320" height="180" fill="url(#g)"/>
  <circle cx="290" cy="160" r="90" fill="${accent}" fill-opacity="0.16"/>
  <g transform="translate(28 42) scale(0.1)"><path d="${mark.replace(/,/g, ' ')}" fill="${fg}"/></g>
  ${text}
</svg>`;
const out = join(res, 'drawable-xhdpi');
mkdirSync(out, { recursive: true });
writeFileSync(join(out, 'banner.png'), await sharp(Buffer.from(svg)).png({ compressionLevel: 9 }).toBuffer());
console.log('wrote', join(out, 'banner.png'), 'for', JSON.stringify(name));
