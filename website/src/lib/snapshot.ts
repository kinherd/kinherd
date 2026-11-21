// SPDX-License-Identifier: Apache-2.0

import raw from '../data/registry.snapshot.json';
import { normalizeRegistry, type Registry } from './registry';

/** The build-time registry snapshot (a copy of server/seed/registry.json; refresh with `pnpm sync:registry`). */
export const snapshot: Registry = normalizeRegistry(raw);

/** Most recent result date in the snapshot (YYYY-MM-DD). */
export const snapshotDate: string = snapshot.results.reduce((m, r) => (r.date > m ? r.date : m), '');
