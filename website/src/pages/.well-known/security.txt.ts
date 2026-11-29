// SPDX-License-Identifier: Apache-2.0

import type { APIRoute } from 'astro';
import { site as cfg } from '../../site.config';

// RFC 9116: Contact may be a web URI. There is no public email address during the private beta; reports go through the
// waitlist form (the security page says how).
export const GET: APIRoute = ({ site }) => {
  const expires = new Date(Date.now() + 365 * 24 * 3600 * 1000).toISOString();
  return new Response(
    `Contact: mailto:${cfg.securityEmail}\nContact: ${new URL(cfg.contactPath, site).href}\nExpires: ${expires}\nPreferred-Languages: en\nCanonical: ${new URL('/.well-known/security.txt', site).href}\nPolicy: ${new URL('/security/', site).href}\n`,
    { headers: { 'Content-Type': 'text/plain; charset=utf-8' } },
  );
};
