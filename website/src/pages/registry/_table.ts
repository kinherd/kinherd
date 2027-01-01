// SPDX-License-Identifier: Apache-2.0

import { formatMs, STATUS_LABEL, type Row, type SortKey, type Status } from '../../lib/registry';

export const columns: { key: SortKey; label: string; class?: string }[] = [
  { key: 'model', label: 'Model' },
  { key: 'device', label: 'Device' },
  { key: 'soc', label: 'SoC', class: 'max-lg:hidden' },
  { key: 'accelerator', label: 'Accelerator' },
  { key: 'status', label: 'Status' },
  { key: 'p50ms', label: 'Latency (p50)', class: 'text-right whitespace-nowrap' },
];

const PILL: Record<Status, [icon: string, colours: string]> = {
  works: ['✓', 'bg-works-bg text-works'],
  tweaks: ['~', 'bg-tweaks-bg text-tweaks'],
  fails: ['✕', 'bg-fails-bg text-fails'],
};

const esc = (s: string) => s.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);

/**
 * One result as a table row, for the build and for the page's script. On a phone the row is a card: the model, then
 * status and latency, then device and accelerator. The roles keep it a table for screen readers there.
 */
export function rowHtml(r: Row): string {
  const note = r.tweaks || r.notes;
  const [icon, colours] = PILL[r.status];
  const td = 'role="cell" class="px-4 py-3 max-sm:p-0';
  const link = 'text-fg hover:text-accent hover:underline';
  return `<tr role="row" class="align-top max-sm:grid max-sm:grid-cols-[fit-content(60%)_minmax(0,1fr)] max-sm:gap-x-4 max-sm:gap-y-2 max-sm:p-4">
<td ${td} max-sm:col-span-2">
<a href="/registry/models/${esc(r.model)}/" class="font-mono font-semibold ${link}">${esc(r.model)}</a>
${r.task ? `<div class="mt-0.5 text-xs text-muted">${esc(r.task)}</div>` : ''}
${note ? `<p class="mt-2 max-w-md text-xs leading-relaxed text-muted">${r.tweaks ? '<span class="font-semibold text-tweaks">Tweak: </span>' : ''}${esc(note)}</p>` : ''}
</td>
<td ${td} max-sm:order-2">
<a href="/registry/devices/${esc(r.deviceSlug)}/" class="${link}">${esc(r.device)}</a>
<div class="mt-0.5 text-xs text-muted lg:hidden">${esc(r.soc)}</div>
</td>
<td ${td} text-muted max-lg:hidden">${esc(r.soc) || '–'}</td>
<td ${td} max-sm:order-2 max-sm:text-right">
<div class="font-medium">${r.accelerator}</div>
<div class="mt-0.5 font-mono text-xs break-words text-muted">${esc(r.backend).replace(':', ':<wbr>') || 'n/a'}</div>
</td>
<td ${td} max-sm:order-1">
<span class="inline-flex items-center gap-1.5 rounded px-2 py-0.5 text-xs font-medium whitespace-nowrap ${colours}"><span aria-hidden="true">${icon}</span>${STATUS_LABEL[r.status]}</span>
</td>
<td ${td} text-right font-mono whitespace-nowrap max-sm:order-1">
${formatMs(r.p50ms)}
${r.p95ms != null ? `<div class="text-xs text-muted">p95 ${formatMs(r.p95ms)}</div>` : ''}
</td>
</tr>`;
}
