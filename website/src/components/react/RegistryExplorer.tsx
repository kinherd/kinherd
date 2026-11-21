// SPDX-License-Identifier: Apache-2.0

import { useEffect, useId, useMemo, useState } from 'react';
import {
  facets,
  fetchLiveRegistry,
  filterRows,
  formatMs,
  sortRows,
  STATUS_LABEL,
  toRows,
  type Accelerator,
  type Filters,
  type Registry,
  type Row,
  type SortDir,
  type SortKey,
  type Status,
} from '../../lib/registry';

export interface RegistryExplorerProps {
  initial: Registry;
  snapshotDate: string;
  hub: string;
  /** Skip the live fetch (tests). */
  offline?: boolean;
}

type Source = { kind: 'snapshot' } | { kind: 'loading' } | { kind: 'live' } | { kind: 'unreachable' };

const FILTER_KEYS = ['q', 'model', 'device', 'soc', 'accelerator', 'status'] as const;

function readQuery(): Filters {
  if (typeof window === 'undefined') return {};
  const p = new URLSearchParams(window.location.search);
  const f: Filters = {};
  for (const k of FILTER_KEYS) {
    const v = p.get(k);
    if (v) (f as Record<string, string>)[k] = v;
  }
  return f;
}

function writeQuery(f: Filters) {
  const p = new URLSearchParams();
  for (const k of FILTER_KEYS) {
    const v = f[k];
    if (v) p.set(k, v);
  }
  const qs = p.toString();
  window.history.replaceState(null, '', qs ? `?${qs}` : window.location.pathname);
}

export function StatusPill({ status }: { status: Status }) {
  const cls = { works: 'bg-works-bg text-works', tweaks: 'bg-tweaks-bg text-tweaks', fails: 'bg-fails-bg text-fails' }[status];
  const icon = { works: '✓', tweaks: '~', fails: '✕' }[status];
  return (
    <span className={`inline-flex items-center gap-1.5 rounded px-2 py-0.5 text-xs font-medium whitespace-nowrap ${cls}`}>
      <span aria-hidden="true">{icon}</span>
      {STATUS_LABEL[status]}
    </span>
  );
}

const columns: { key: SortKey; label: string; className?: string }[] = [
  { key: 'model', label: 'Model' },
  { key: 'device', label: 'Device' },
  { key: 'soc', label: 'SoC', className: 'hidden lg:table-cell' },
  { key: 'accelerator', label: 'Accelerator' },
  { key: 'status', label: 'Status' },
  { key: 'p50ms', label: 'Latency (p50)', className: 'text-right' },
];

function Select(props: { label: string; value: string; options: string[]; onChange: (v: string) => void; format?: (v: string) => string }) {
  const id = useId();
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <label htmlFor={id} className="text-xs font-medium text-muted">
        {props.label}
      </label>
      <select
        id={id}
        value={props.value}
        onChange={(e) => props.onChange(e.target.value)}
        className="h-10 min-w-0 rounded-lg border border-line-strong bg-elevated px-3 text-sm text-fg"
      >
        <option value="">All</option>
        {props.options.map((o) => (
          <option key={o} value={o}>
            {props.format ? props.format(o) : o}
          </option>
        ))}
      </select>
    </div>
  );
}

export default function RegistryExplorer({ initial, snapshotDate, hub, offline = false }: RegistryExplorerProps) {
  const [registry, setRegistry] = useState<Registry>(initial);
  const [source, setSource] = useState<Source>(offline ? { kind: 'snapshot' } : { kind: 'loading' });
  const [filters, setFilters] = useState<Filters>({});
  const [sort, setSort] = useState<{ key: SortKey; dir: SortDir }>({ key: 'status', dir: 'asc' });
  const searchId = useId();

  useEffect(() => {
    setFilters(readQuery());
  }, []);

  useEffect(() => {
    if (offline) return;
    let alive = true;
    fetchLiveRegistry(hub, { timeoutMs: 5000 })
      .then((reg) => {
        if (!alive) return;
        setRegistry(reg);
        setSource({ kind: 'live' });
      })
      .catch(() => alive && setSource({ kind: 'unreachable' }));
    return () => {
      alive = false;
    };
  }, [hub, offline]);

  const rows = useMemo(() => toRows(registry), [registry]);
  const opts = useMemo(() => facets(rows), [rows]);
  const visible = useMemo(() => sortRows(filterRows(rows, filters), sort.key, sort.dir), [rows, filters, sort]);

  const update = (patch: Partial<Filters>) => {
    const next = { ...filters, ...patch };
    setFilters(next);
    writeQuery(next);
  };
  const clear = () => {
    setFilters({});
    writeQuery({});
  };
  const toggleSort = (key: SortKey) =>
    setSort((s) => (s.key === key ? { key, dir: s.dir === 'asc' ? 'desc' : 'asc' } : { key, dir: 'asc' }));
  const active = FILTER_KEYS.some((k) => filters[k]);

  return (
    <div>
      <div className="flex flex-wrap items-center gap-3 text-sm" role="status" aria-live="polite">
        <SourceBadge source={source} snapshotDate={snapshotDate} />
      </div>

      <form className="mt-5 grid gap-3 sm:grid-cols-2 lg:grid-cols-6" role="search" aria-label="Filter results" onSubmit={(e) => e.preventDefault()}>
        <div className="flex min-w-0 flex-col gap-1 sm:col-span-2 lg:col-span-1">
          <label htmlFor={searchId} className="text-xs font-medium text-muted">
            Search
          </label>
          <input
            id={searchId}
            type="search"
            value={filters.q ?? ''}
            placeholder="e.g. fp16, MDLA, CLIP"
            onChange={(e) => update({ q: e.target.value })}
            className="h-10 rounded-lg border border-line-strong bg-elevated px-3 text-sm text-fg placeholder:text-muted"
          />
        </div>
        <Select label="Model" value={filters.model ?? ''} options={opts.models} onChange={(v) => update({ model: v })} />
        <Select label="Device" value={filters.device ?? ''} options={opts.devices} onChange={(v) => update({ device: v })} />
        <Select label="SoC" value={filters.soc ?? ''} options={opts.socs} onChange={(v) => update({ soc: v })} />
        <Select
          label="Accelerator"
          value={filters.accelerator ?? ''}
          options={opts.accelerators}
          onChange={(v) => update({ accelerator: v as Accelerator | '' })}
        />
        <Select
          label="Status"
          value={filters.status ?? ''}
          options={['works', 'tweaks', 'fails']}
          format={(v) => STATUS_LABEL[v as Status]}
          onChange={(v) => update({ status: v as Status | '' })}
        />
      </form>

      <div className="mt-4 flex items-center justify-between gap-3 text-sm text-muted">
        <p aria-live="polite" data-testid="result-count">
          {visible.length} of {rows.length} results
        </p>
        {active && (
          <button type="button" onClick={clear} className="rounded-md px-2 py-1 font-medium text-accent hover:bg-subtle">
            Clear filters
          </button>
        )}
      </div>

      <div className="mt-3 overflow-x-auto rounded-md border border-line">
        <table className="w-full min-w-[42rem] border-collapse text-left text-sm">
          <caption className="sr-only">Model and device compatibility results. Column headers sort the table.</caption>
          <thead className="bg-subtle text-xs text-muted">
            <tr>
              {columns.map((c) => (
                <th
                  key={c.key}
                  scope="col"
                  className={`px-4 py-3 font-medium ${c.className ?? ''}`}
                  aria-sort={sort.key === c.key ? (sort.dir === 'asc' ? 'ascending' : 'descending') : 'none'}
                >
                  <button
                    type="button"
                    onClick={() => toggleSort(c.key)}
                    className="inline-flex items-center gap-1 rounded hover:text-fg"
                  >
                    {c.label}
                    <span aria-hidden="true" className="font-mono">
                      {sort.key === c.key ? (sort.dir === 'asc' ? '↑' : '↓') : '↕'}
                    </span>
                  </button>
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="divide-y divide-line">
            {visible.map((r, i) => (
              <ResultRow key={`${r.model}|${r.device}|${r.backend}|${r.status}|${i}`} r={r} />
            ))}
            {visible.length === 0 && (
              <tr>
                <td colSpan={columns.length} className="px-4 py-10 text-center text-muted">
                  No results match these filters.
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}

function ResultRow({ r }: { r: Row }) {
  const note = r.tweaks || r.notes;
  return (
    <tr className="align-top">
      <td className="px-4 py-3">
        <a href={`/registry/models/${r.model}/`} className="font-mono font-semibold text-fg hover:text-accent hover:underline">
          {r.model}
        </a>
        {r.task && <div className="mt-0.5 text-xs text-muted">{r.task}</div>}
        {note && (
          <p className="mt-2 max-w-md text-xs leading-relaxed text-muted">
            {r.tweaks && <span className="font-semibold text-tweaks">Tweak: </span>}
            {note}
          </p>
        )}
      </td>
      <td className="px-4 py-3">
        <a href={`/registry/devices/${r.deviceSlug}/`} className="text-fg hover:text-accent hover:underline">
          {r.device}
        </a>
        <div className="mt-0.5 text-xs text-muted lg:hidden">{r.soc}</div>
      </td>
      <td className="hidden px-4 py-3 text-muted lg:table-cell">{r.soc || '–'}</td>
      <td className="px-4 py-3">
        <div className="font-medium">{r.accelerator}</div>
        <div className="mt-0.5 font-mono text-xs break-all text-muted">{r.backend || 'n/a'}</div>
      </td>
      <td className="px-4 py-3">
        <StatusPill status={r.status} />
      </td>
      <td className="px-4 py-3 text-right font-mono whitespace-nowrap">
        {formatMs(r.p50ms)}
        {r.p95ms != null && <div className="text-xs text-muted">p95 {formatMs(r.p95ms)}</div>}
      </td>
    </tr>
  );
}

function SourceBadge({ source, snapshotDate }: { source: Source; snapshotDate: string }) {
  const dot = 'size-2 rounded-full';
  switch (source.kind) {
    case 'live':
      return (
        <span className="inline-flex items-center gap-2 rounded border border-line px-2 py-0.5">
          <span className={`${dot} bg-works`} aria-hidden="true" /> Live from the hub’s public registry
        </span>
      );
    case 'loading':
      return (
        <span className="inline-flex items-center gap-2 rounded border border-line px-2 py-0.5 text-muted">
          <span className={`${dot} bg-tweaks`} aria-hidden="true" /> Showing the {snapshotDate} snapshot, checking the live registry…
        </span>
      );
    case 'unreachable':
      return (
        <span className="inline-flex items-center gap-2 rounded border border-line px-2 py-0.5 text-muted">
          <span className={`${dot} bg-line-strong`} aria-hidden="true" /> Snapshot of {snapshotDate}. The live registry is not reachable
          right now.
        </span>
      );
    default:
      return (
        <span className="inline-flex items-center gap-2 rounded border border-line px-2 py-0.5 text-muted">
          <span className={`${dot} bg-line-strong`} aria-hidden="true" /> Snapshot of {snapshotDate}
        </span>
      );
  }
}
