// SPDX-License-Identifier: Apache-2.0

import { site } from '../site.config';

/** The accent colours of site.config.ts as CSS custom properties, for styles/tokens.css. Inlined in <head> of every page and the docs. */
export function brandStyle(): string {
  const { accent, onAccent, accentLow, accentHigh } = site.colors;
  const vars = Object.entries({ accent, 'on-accent': onAccent, 'accent-low': accentLow, 'accent-high': accentHigh });
  return `:root{${vars.map(([name, c]) => `--${name}-light:${c.light};--${name}-dark:${c.dark};`).join('')}}`;
}
