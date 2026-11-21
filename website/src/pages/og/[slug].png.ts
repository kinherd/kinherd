// SPDX-License-Identifier: Apache-2.0

/**
 * Open Graph / Twitter card images, rendered at build time with satori (SVG) and sharp (PNG). No external services.
 */
import type { APIRoute, GetStaticPaths } from 'astro';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import satori from 'satori';
import sharp from 'sharp';
import { site } from '../../site.config';

const pages: Record<string, { eyebrow: string; title: string }> = {
  default: { eyebrow: site.positioning, title: site.tagline },
  home: { eyebrow: site.positioning, title: site.tagline },
  product: { eyebrow: 'Product', title: 'One hub in front of every device you own' },
  registry: { eyebrow: 'Compatibility registry', title: 'Does model X run on device Y?' },
  sandbox: { eyebrow: 'Live demo', title: 'Your browser becomes a node. Your photo never leaves it.' },
  'use-cases': { eyebrow: 'Use cases', title: 'What people run on the devices they already own' },
  pricing: { eyebrow: 'Pricing', title: 'Free. No paid tiers.' },
  devices: { eyebrow: 'OEM / device makers', title: 'Ship devices that are AI-ready on day one' },
  security: { eyebrow: 'Security & privacy', title: 'Private by architecture' },
  about: { eyebrow: 'About', title: 'Useful AI should not require uploading your life' },
  changelog: { eyebrow: 'Changelog', title: 'What’s new' },
  waitlist: { eyebrow: 'Private beta', title: 'Join the waitlist' },
  legal: { eyebrow: 'Legal', title: site.name },
  docs: { eyebrow: 'Documentation', title: 'Run a hub, connect your devices, call one API' },
};

export const getStaticPaths: GetStaticPaths = () => Object.keys(pages).map((slug) => ({ params: { slug } }));

const require = createRequire(import.meta.url);
const font = (w: number) => readFileSync(require.resolve(`@fontsource/inter/files/inter-latin-${w}-normal.woff`));
const fonts = [
  { name: 'Inter', data: font(400), weight: 400 as const, style: 'normal' as const },
  { name: 'Inter', data: font(700), weight: 700 as const, style: 'normal' as const },
];

/** Wordmark strokes ("kinherd", except the bowl of the d and the dot of the i), the same paths as Logo.astro. */
const WORDMARK =
  'M1.5 3V24M11 10 1.5 19.5M5.5 15.5 11.5 24M16 10V24M21.5 24V10M21.5 15.5a5.5 5.5 0 0 1 11 0V24M38 3V24M38 15.5a5.5 5.5 0 0 1 11 0V24M54 17h14a7 7 0 1 0-2.1 4.9M73 24V10M73 16c0-4 2.5-6 6.5-6M97.5 3V24';

type Node = { type: string; props: Record<string, unknown> & { children?: unknown } };
const h = (type: string, style: Record<string, unknown>, children?: unknown): Node => ({ type, props: { style, children } });

export const GET: APIRoute = async ({ params }) => {
  const p = pages[params['slug'] ?? 'default'] ?? pages['default']!;
  const accent = site.colors.accent.dark;
  // The lockup from tools/brand/kinherd/lockup.svg (mark and outlined wordmark), coloured for the dark card.
  const lockup =
    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 142 32" width="284" height="64">` +
    `<circle cx="10" cy="11" r="5.5" fill="#fafafa"/><circle cx="23" cy="9.5" r="4" fill="#fafafa"/><circle cx="9.5" cy="24" r="4" fill="#fafafa"/><circle cx="22.5" cy="22.5" r="5.5" fill="${accent}"/>` +
    `<g transform="translate(42 3.5)"><path fill="none" stroke="#fafafa" stroke-width="3" stroke-linecap="round" d="${WORDMARK}"/>` +
    `<circle cx="90.5" cy="17" r="7" fill="none" stroke="#fafafa" stroke-width="3"/><circle cx="16" cy="4.5" r="2.1" fill="${accent}"/></g></svg>`;
  const brand: Node = {
    type: 'img',
    props: { src: `data:image/svg+xml;base64,${Buffer.from(lockup).toString('base64')}`, width: 284, height: 64, alt: site.name, style: {} },
  };
  const tree = h(
    'div',
    { width: 1200, height: 630, boxSizing: 'border-box', display: 'flex', flexDirection: 'column', justifyContent: 'space-between', padding: 72, background: '#09090b', color: '#fafafa', fontFamily: 'Inter' },
    [
      h('div', { display: 'flex', alignItems: 'center' }, [brand]),
      h('div', { display: 'flex', flexDirection: 'column', gap: 24 }, [
        h('div', { display: 'flex', fontSize: 26, color: accent, letterSpacing: 2 }, p.eyebrow.toUpperCase()),
        h('div', { display: 'flex', fontSize: 66, fontWeight: 700, lineHeight: 1.1, maxWidth: 1000, letterSpacing: -1.5 }, p.title),
      ]),
      h('div', { display: 'flex', justifyContent: 'space-between', fontSize: 26, color: '#a1a1aa' }, [
        h('div', { display: 'flex' }, 'Data stays home · nodes dial out · every call audited'),
        h('div', { display: 'flex' }, site.domain),
      ]),
    ],
  );
  const svg = await satori(tree as unknown as Parameters<typeof satori>[0], { width: 1200, height: 630, fonts });
  const png = await sharp(Buffer.from(svg)).png({ compressionLevel: 9 }).toBuffer();
  return new Response(new Uint8Array(png), { headers: { 'Content-Type': 'image/png' } });
};
