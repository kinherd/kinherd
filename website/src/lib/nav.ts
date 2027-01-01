// SPDX-License-Identifier: Apache-2.0

import { site } from '../site.config';

/** Site navigation, shared by the marketing header/footer and the docs header. */
export interface NavLink {
  href: string;
  label: string;
}

export const mainNav: NavLink[] = [
  { href: '/product/', label: 'Product' },
  { href: '/use-cases/', label: 'Use cases' },
  { href: '/registry/', label: 'Registry' },
  { href: '/sandbox/', label: 'Live demo' },
  { href: '/docs/getting-started/introduction/', label: 'Docs' },
  { href: '/download/', label: 'Download' },
  { href: site.repoUrl, label: 'GitHub' },
];

/** The way across to Kinherd Cloud, the marketplace: in the header, in the footer and once in the home page's first screen. */
export const cloudLink: NavLink = { href: 'https://kinherd.com', label: 'Kinherd Cloud' };

/** The one sentence for the difference between the two, the same everywhere (README.md too: tests/claims.test.ts). */
export const cloudDifference =
  'With Kinherd you run your own hub, for yourself and the people you choose. Kinherd Cloud is a marketplace where people make their devices available to each other, for credits.';

export const footerNav: { title: string; links: NavLink[] }[] = [
  {
    title: 'Product',
    links: [
      { href: '/product/', label: 'Overview' },
      { href: '/use-cases/', label: 'Use cases' },
      { href: '/registry/', label: 'Compatibility registry' },
      { href: '/sandbox/', label: 'Live demo' },
      { href: '/devices/', label: 'For device makers' },
      { href: '/changelog/', label: 'Changelog' },
    ],
  },
  {
    title: 'Developers',
    links: [
      { href: '/download/', label: 'Download' },
      { href: '/docs/getting-started/introduction/', label: 'Documentation' },
      { href: '/docs/getting-started/quickstart/', label: 'Quickstart' },
      { href: '/docs/getting-started/hub/', label: 'Run a hub' },
      { href: '/docs/api/openai/', label: 'OpenAI-compatible API' },
      { href: '/docs/api/anthropic/', label: 'Anthropic-compatible API' },
      { href: '/docs/api/proxy/', label: 'Proxy for sealed hubs' },
      { href: '/docs/reference/node-protocol/', label: 'Node protocol' },
      { href: '/docs/reference/model-package/', label: 'Model packages' },
    ],
  },
  {
    title: 'Project',
    links: [
      { href: '/about/', label: 'About' },
      { href: '/security/', label: 'Security and privacy' },
      { href: '/open-source/', label: 'Open source and our promise' },
      { href: site.repoUrl, label: 'Source on GitHub' },
    ],
  },
  {
    title: 'Legal',
    links: [
      { href: '/legal/privacy/', label: 'Privacy notice' },
      { href: '/legal/terms/', label: 'Terms of use' },
      { href: '/legal/cookies/', label: 'Cookie notice' },
    ],
  },
];
