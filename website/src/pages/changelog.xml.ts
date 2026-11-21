// SPDX-License-Identifier: Apache-2.0

import type { APIRoute } from 'astro';
import { atomFeed, entries } from '../data/changelog';
import { site } from '../site.config';

/** Atom feed of the changelog, static at /changelog.xml (no third-party service). */
export const GET: APIRoute = ({ site: origin }) =>
  new Response(atomFeed(entries, { siteUrl: origin?.href ?? site.url, name: site.name }), {
    headers: { 'Content-Type': 'application/atom+xml; charset=utf-8' },
  });
