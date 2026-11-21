// SPDX-License-Identifier: Apache-2.0

import { site } from '../site.config';

/** CSS custom properties for the brand colours, for both themes. Inlined in <head> of every page and the docs. */
export function brandStyle(): string {
  const c = site.colors;
  const vars = (t: 'light' | 'dark') =>
    `--brand-accent:${c.accent[t]};--brand-on-accent:${c.onAccent[t]};--brand-accent-low:${c.accentLow[t]};--brand-accent-high:${c.accentHigh[t]};` +
    `--sl-color-accent:${c.accent[t]};--sl-color-accent-low:${c.accentLow[t]};--sl-color-accent-high:${c.accentHigh[t]};`;
  return `:root{${vars('dark')}}:root[data-theme='light']{${vars('light')}}`;
}
