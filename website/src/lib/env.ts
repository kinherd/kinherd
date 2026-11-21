// SPDX-License-Identifier: Apache-2.0

import { site } from '../site.config';

/** The hub's public base URL used by the build (PUBLIC_HUB_URL at build time, else site.config.ts). No trailing slash. */
export const HUB_URL: string = site.hubUrl;

/** The site's calls to /public/v1/* go to its own origin: the hub serves the site there, or it is the hub's origin. */
export const SAME_ORIGIN_PUBLIC: boolean = site.siteOnHub || new URL(site.hubUrl).origin === new URL(site.url).origin;

/**
 * Base for the site's requests to the hub's /public/v1/*: '' (same-origin, relative paths) when the hub serves the
 * site (site.siteOnHub, PUBLIC_SITE_ON_HUB), else the hub's URL (cross-origin, needs the site's origin in the hub's
 * AIGW_PUBLIC_ORIGINS). HUB_URL stays the display URL either way.
 */
export const HUB_BASE: string = SAME_ORIGIN_PUBLIC ? '' : site.hubUrl;

/** Set PUBLIC_SKIP_MODEL=1 to hide the in-browser model (CI without the model file). */
export const SKIP_MODEL: boolean = import.meta.env?.PUBLIC_SKIP_MODEL === '1';
