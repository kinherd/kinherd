// SPDX-License-Identifier: Apache-2.0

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
];

/** The one pointer to the hosted service: a single small line in the footer (marketing and docs). */
export const cloudLink: NavLink = { href: 'https://kinherd.com', label: 'Kinherd Cloud' };

export const footerNav: { title: string; links: NavLink[] }[] = [
  {
    title: 'Product',
    links: [
      { href: '/product/', label: 'Overview' },
      { href: '/use-cases/', label: 'Use cases' },
      { href: '/registry/', label: 'Compatibility registry' },
      { href: '/sandbox/', label: 'Live demo' },
      { href: '/devices/', label: 'AI-ready devices (OEM)' },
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
      { href: '/docs/reference/node-protocol/', label: 'Node protocol' },
      { href: '/docs/reference/model-package/', label: 'Model packages' },
    ],
  },
  {
    title: 'Project',
    links: [
      { href: '/about/', label: 'About' },
      { href: '/security/', label: 'Security & privacy' },
      { href: '/open-source/', label: 'Open source & community' },
    ],
  },
  {
    title: 'Legal',
    links: [
      { href: '/legal/privacy/', label: 'Privacy policy' },
      { href: '/legal/terms/', label: 'Terms of use' },
      { href: '/legal/cookies/', label: 'Cookie notice' },
    ],
  },
];
