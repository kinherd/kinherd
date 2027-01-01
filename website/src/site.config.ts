// SPDX-License-Identifier: Apache-2.0

/**
 * Brand and deployment settings in one place.
 *
 * The product name is Kinherd (logo sources: tools/brand/kinherd/, drawn inline by Logo.astro). Everything a rebrand touches lives here: name, tagline, domain, operator line,
 * colours and the wordmark. Each brand/deployment value is the first argument of `pick`
 * below: change that one literal (or set the env var named next to it at build time) and the whole site, the docs,
 * Open Graph images, JSON-LD, sitemap, robots.txt, security.txt and the CSP follow.
 *
 * The build refuses to finish while the output still contains placeholders (`example.com`, `[… to be decided]`):
 * scripts/check-placeholders.mjs. Set SITE_ALLOW_PLACEHOLDERS=1 for preview builds.
 */

/** Build-time override: a PUBLIC_* variable from Vite/Astro (import.meta.env) or, in Node scripts, process.env. */
function env(key: string): string | undefined {
  // Written as `import.meta.env` so Vite substitutes it; undefined when Node runs this file directly.
  const meta = import.meta.env as Record<string, unknown> | undefined;
  const proc = (globalThis as { process?: { env?: Record<string, string | undefined> } }).process?.env;
  const v = meta?.[key] ?? proc?.[key];
  return typeof v === 'string' && v.trim() ? v.trim() : undefined;
}
const pick = (fallback: string, ...keys: string[]): string => keys.map(env).find((v) => v !== undefined) ?? fallback;
const noSlash = (u: string) => u.replace(/\/+$/, '');

// ---- One line each once the brand is chosen ------------------------------------------------------------------
const name = pick('Kinherd', 'PUBLIC_BRAND_NAME'); // product name
const workingName = pick('0', 'PUBLIC_BRAND_WORKING_NAME') === '1'; // '1' adds "is a working name" notes
const url = noSlash(pick('https://kinherd.dev', 'PUBLIC_SITE_URL', 'SITE_URL')); // website origin
const domain = new URL(url).hostname;
/**
 * Who runs this: shown in the footer and the legal notices. Deliberately no company, personal name or address until
 * the owner decides them (website/README.md "Open for the owner").
 */
const operator = pick('an open-source project', 'PUBLIC_OPERATOR');
// ----------------------------------------------------------------------------------------------------------------

export const site = {
  /** Product name. PUBLIC_BRAND_NAME. */
  name,
  /** The name is still a working name (footer, about and terms then say so). PUBLIC_BRAND_WORKING_NAME=1 to show. */
  workingName,
  /** Short name for tight spaces (mobile header, OG image footer). */
  shortName: 'Kinherd',
  /** The home page headline, also in the footer and on the link preview image. */
  tagline: 'Run AI models on the phones, TVs and computers you already own',
  /** The home page <title> (kept under about 60 characters so search results do not cut it). */
  homeTitle: 'Kinherd: self-hosted AI on your own devices',
  /** The small line above the headline (home page and link preview image). */
  positioning: 'Free and open source, on your own hub',
  /** What Kinherd is, in one sentence. README.md opens with the same one (tests/claims.test.ts). */
  description:
    'Kinherd is free, open-source software that runs AI models on the phones, TVs and computers you already own, through one small hub you run yourself.',
  /** Canonical origin of the website (no trailing slash). PUBLIC_SITE_URL (or SITE_URL). */
  url,
  /** Domain shown in copy: the host of `url`. */
  domain,
  /** What the project is, for the footer and legal notices ("… an open-source project"). PUBLIC_OPERATOR. */
  operator,
  /** Where to report a problem: the security page, which names the address below. */
  contactPath: '/security/',
  /** Security reports by email until the repository is public (GitHub private reporting then): the maintainer's
   * existing address, also used on kinherd.com. */
  securityEmail: 'hello@kinherd.com',
  /** Source repository (public since 2026-11-29). */
  repoUrl: 'https://github.com/kinherd/kinherd',
  /**
   * The one accent colour. `light` is used on light backgrounds and `dark` on dark ones; both pass WCAG AA
   * (≥ 4.5:1) for text on the page background. `onAccent` is the text colour on an accent-filled button.
   */
  colors: {
    accent: { light: '#0b6b61', dark: '#6cc3b6' },
    onAccent: { light: '#ffffff', dark: '#0e1716' },
    /** Tints of the same hue: subtle backgrounds (low) and strong text (high). */
    accentLow: { light: '#e2efec', dark: '#17302c' },
    accentHigh: { light: '#07463f', dark: '#b9e4dd' },
  },
} as const;

export type SiteConfig = typeof site;
