// SPDX-License-Identifier: Apache-2.0

import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { site } from '../src/site.config';

// Vitest runs from website/.
const src = join(process.cwd(), 'src');
const tokens = readFileSync(join(src, 'styles/tokens.css'), 'utf8');

type Rgb = [number, number, number];
const hex = (s: string) => [1, 3, 5].map((i) => parseInt(s.slice(i, i + 2), 16)) as Rgb;

/** A token's colour in one theme; a tint like rgb(1 2 3 / 0.12) is laid over the card colour. */
function token(name: string, theme: 'light' | 'dark'): Rgb {
  const accent = { accent: 'accent', 'on-accent': 'onAccent', 'accent-low': 'accentLow', 'accent-high': 'accentHigh' }[name];
  if (accent) return hex(site.colors[accent as keyof typeof site.colors][theme]);
  const m = new RegExp(`--c-${name}: light-dark\\((#\\w{6}), (?:(#\\w{6})|rgb\\((\\d+) (\\d+) (\\d+) / ([\\d.]+)\\))\\);`).exec(tokens);
  if (!m) throw new Error(`no token --c-${name}`);
  if (theme === 'light') return hex(m[1]!);
  if (m[2]) return hex(m[2]);
  const under = token('elevated', 'dark');
  return under.map((v, i) => Number(m[3 + i]) * Number(m[6]) + v * (1 - Number(m[6]))) as Rgb;
}

const luminance = (c: Rgb) => {
  const [r, g, b] = c.map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4)) as Rgb;
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
};
const ratio = (a: Rgb, b: Rgb) => {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x) as [number, number];
  return (hi + 0.05) / (lo + 0.05);
};

const surfaces = ['bg', 'subtle', 'elevated'];
const pairs: [text: string, on: string[], atLeast: number][] = [
  ...['fg', 'muted', 'accent', 'accent-high'].map((t): [string, string[], number] => [t, surfaces, 4.5]),
  ...['works', 'tweaks', 'fails'].map((t): [string, string[], number] => [t, ['bg', 'elevated', `${t}-bg`], 4.5]),
  ['fg', ['accent-low'], 4.5],
  ['accent-high', ['accent-low'], 4.5],
  ['on-accent', ['accent', 'accent-high'], 4.5],
  ['control', surfaces, 3],
];

describe.each(['light', 'dark'] as const)('palette, %s', (theme) => {
  it.each(pairs.flatMap(([text, on, atLeast]) => on.map((o) => [text, o, atLeast] as const)))('%s on %s is at least %d:1', (text, on, atLeast) => {
    expect(ratio(token(text, theme), token(on, theme))).toBeGreaterThanOrEqual(atLeast);
  });
});

it('no other source file has a colour of its own', () => {
  const walk = (dir: string): string[] =>
    readdirSync(dir).flatMap((f) => (statSync(join(dir, f)).isDirectory() ? walk(join(dir, f)) : [join(dir, f)]));
  const files = walk(src).filter((f) => /\.(astro|tsx?|css)$/.test(f) && !/tokens\.css$|site\.config\.ts$|pages\/og\//.test(f));
  const found = files.filter((f) => /#[0-9a-f]{6}\b|(bg|text|border)-(zinc|gray|slate)-/i.test(readFileSync(f, 'utf8')));
  expect(found.map((f) => f.slice(src.length))).toEqual([]);
});
