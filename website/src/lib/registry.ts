// SPDX-License-Identifier: Apache-2.0

/**
 * The model × device compatibility registry: types, normalisation and the pure filter/sort/stats logic used by the
 * registry pages, the landing teaser and the sandbox.
 *
 * Two input shapes are accepted:
 *  - the hub's seed / build-time snapshot (server/seed/registry.json): `devices[]`, `models[]`, and `results[]`
 *    whose `device` is a device *name*;
 *  - the hub's public endpoint `GET /public/v1/registry`: `results[]` whose `device` is an object.
 */

export type Status = 'works' | 'tweaks' | 'fails';
export type Accelerator = 'NPU' | 'GPU' | 'CPU' | 'Unknown';

export interface Device {
  name: string;
  manufacturer: string;
  model: string;
  soc: string;
  os: string;
  ramMB: number;
  accelerators: string[];
  notes?: string;
  slug: string;
}

export interface ModelInfo {
  id: string;
  version: string;
  task?: string;
  sizeMB?: number;
  source?: string;
  license?: string;
}

export interface Result {
  model: string;
  version: string;
  device: string; // device name
  backend: string;
  accelerator: Accelerator;
  status: Status;
  p50ms: number | null;
  p95ms: number | null;
  accuracy?: string;
  tweaks?: string;
  notes?: string;
  source?: string;
  date: string;
}

export interface Registry {
  devices: Device[];
  models: ModelInfo[];
  results: Result[];
}

/** A result joined with its device, for tables. */
export interface Row extends Result {
  soc: string;
  manufacturer: string;
  deviceSlug: string;
  task?: string;
}

export const STATUS_LABEL: Record<Status, string> = {
  works: 'Works',
  tweaks: 'Works with tweaks',
  fails: 'Fails',
};

export const STATUS_ORDER: Record<Status, number> = { works: 0, tweaks: 1, fails: 2 };

export function slugify(s: string): string {
  return s
    .toLowerCase()
    .normalize('NFKD')
    .replace(/[^\w\s-]/g, '')
    .trim()
    .replace(/[\s_]+/g, '-')
    .replace(/-+/g, '-');
}

export function normStatus(s: unknown): Status | null {
  switch (String(s ?? '').trim().toLowerCase()) {
    case 'works':
    case 'ok':
    case 'working':
      return 'works';
    case 'tweaks':
    case 'works-with-tweaks':
    case 'works_with_tweaks':
      return 'tweaks';
    case 'fails':
    case 'fail':
    case 'broken':
      return 'fails';
    default:
      return null;
  }
}

/** Which accelerator class a runtime backend string names. */
export function acceleratorOf(backend: string): Accelerator {
  const b = backend.toLowerCase();
  if (!b) return 'Unknown';
  if (b.includes('npu') || b.includes('nnapi') || b.includes('mdla') || b.includes('tpu') || b.includes('hailo')) return 'NPU';
  if (b.includes('gpu') || b.includes('webgpu') || b.includes('metal') || b.includes('mali')) return 'GPU';
  if (b.includes('cpu') || b.includes('xnnpack') || b.includes('wasm')) return 'CPU';
  return 'Unknown';
}

const str = (v: unknown): string => (typeof v === 'string' ? v : v == null ? '' : String(v));
const num = (v: unknown): number | null => (typeof v === 'number' && Number.isFinite(v) ? v : null);
const obj = (v: unknown): Record<string, unknown> => (v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : {});
const arr = (v: unknown): unknown[] => (Array.isArray(v) ? v : []);

function toDevice(raw: unknown): Device | null {
  const d = obj(raw);
  const manufacturer = str(d['manufacturer']).trim();
  const model = str(d['model']).trim();
  const name = str(d['name']).trim() || [manufacturer, model].filter(Boolean).join(' ');
  if (!name) return null;
  const dev: Device = {
    name,
    manufacturer,
    model,
    soc: str(d['soc']),
    os: str(d['os']),
    ramMB: num(d['ramMB']) ?? 0,
    accelerators: arr(d['accelerators']).map(str).filter(Boolean),
    slug: slugify(name),
  };
  const notes = str(d['notes']);
  if (notes) dev.notes = notes;
  return dev;
}

function toModel(raw: unknown): ModelInfo | null {
  const m = obj(raw);
  const id = str(m['id']).trim();
  if (!id) return null;
  const out: ModelInfo = { id, version: str(m['version']) };
  if (m['task']) out.task = str(m['task']);
  const size = num(m['sizeMB']);
  if (size != null) out.sizeMB = size;
  if (m['source']) out.source = str(m['source']);
  if (m['license']) out.license = str(m['license']);
  return out;
}

/** Normalise either input shape; malformed entries are dropped, never thrown on. */
export function normalizeRegistry(raw: unknown, extraModels: unknown[] = []): Registry {
  const root = obj(raw);
  const devices = new Map<string, Device>();
  for (const d of arr(root['devices'])) {
    const dev = toDevice(d);
    if (dev) devices.set(dev.name, dev);
  }
  const models = new Map<string, ModelInfo>();
  for (const m of [...arr(root['models']), ...extraModels]) {
    const mi = toModel(m);
    if (mi && !models.has(mi.id)) models.set(mi.id, mi);
  }
  const results: Result[] = [];
  for (const r of arr(root['results'])) {
    const o = obj(r);
    const status = normStatus(o['status']);
    const model = str(o['model']).trim();
    if (!status || !model) continue;
    let deviceName: string;
    if (typeof o['device'] === 'string') {
      deviceName = o['device'];
    } else {
      const dev = toDevice(o['device']);
      if (!dev) continue;
      if (!devices.has(dev.name)) devices.set(dev.name, dev);
      deviceName = dev.name;
    }
    if (!deviceName) continue;
    if (!devices.has(deviceName)) {
      devices.set(deviceName, { name: deviceName, manufacturer: '', model: '', soc: '', os: '', ramMB: 0, accelerators: [], slug: slugify(deviceName) });
    }
    const backend = str(o['backend']);
    const res: Result = {
      model,
      version: str(o['version']),
      device: deviceName,
      backend,
      accelerator: acceleratorOf(backend),
      status,
      p50ms: num(o['p50ms']),
      p95ms: num(o['p95ms']),
      date: str(o['date']).slice(0, 10),
    };
    for (const k of ['accuracy', 'tweaks', 'notes', 'source'] as const) {
      const v = str(o[k]);
      if (v) res[k] = v;
    }
    results.push(res);
    if (!models.has(model)) models.set(model, { id: model, version: res.version });
  }
  return { devices: [...devices.values()], models: [...models.values()], results };
}

export function toRows(reg: Registry): Row[] {
  const byName = new Map(reg.devices.map((d) => [d.name, d]));
  const tasks = new Map(reg.models.map((m) => [m.id, m.task]));
  return reg.results.map((r) => {
    const d = byName.get(r.device);
    const row: Row = { ...r, soc: d?.soc ?? '', manufacturer: d?.manufacturer ?? '', deviceSlug: d?.slug ?? slugify(r.device) };
    const task = tasks.get(r.model);
    if (task) row.task = task;
    return row;
  });
}

export interface Filters {
  q?: string;
  model?: string;
  device?: string;
  soc?: string;
  accelerator?: Accelerator | '';
  status?: Status | '';
}

export function filterRows(rows: Row[], f: Filters): Row[] {
  const q = (f.q ?? '').trim().toLowerCase();
  return rows.filter((r) => {
    if (f.model && r.model !== f.model) return false;
    if (f.device && r.device !== f.device) return false;
    if (f.soc && r.soc !== f.soc) return false;
    if (f.accelerator && r.accelerator !== f.accelerator) return false;
    if (f.status && r.status !== f.status) return false;
    if (q) {
      const hay = [r.model, r.device, r.soc, r.backend, r.notes, r.tweaks, r.manufacturer].join(' ').toLowerCase();
      if (!q.split(/\s+/).every((t) => hay.includes(t))) return false;
    }
    return true;
  });
}

export type SortKey = 'model' | 'device' | 'soc' | 'accelerator' | 'status' | 'p50ms' | 'date';
export type SortDir = 'asc' | 'desc';

export function sortRows(rows: Row[], key: SortKey, dir: SortDir = 'asc'): Row[] {
  const sign = dir === 'asc' ? 1 : -1;
  const tie = (a: Row, b: Row) => a.model.localeCompare(b.model) || a.device.localeCompare(b.device) || a.backend.localeCompare(b.backend);
  return [...rows].sort((a, b) => {
    if (key === 'p50ms') {
      // Rows without a latency always sort last, whatever the direction.
      if (a.p50ms == null || b.p50ms == null) {
        if (a.p50ms == null && b.p50ms == null) return tie(a, b);
        return a.p50ms == null ? 1 : -1;
      }
      return sign * (a.p50ms - b.p50ms) || tie(a, b);
    }
    const c = key === 'status' ? STATUS_ORDER[a.status] - STATUS_ORDER[b.status] : String(a[key]).localeCompare(String(b[key]));
    return sign * c || tie(a, b);
  });
}

export interface Stats {
  results: number;
  models: number;
  devices: number;
  socs: number;
  works: number;
  tweaks: number;
  fails: number;
  fastestNpu: Result | null;
}

export function stats(reg: Registry): Stats {
  const s: Stats = {
    results: reg.results.length,
    models: new Set(reg.results.map((r) => r.model)).size,
    devices: new Set(reg.results.map((r) => r.device)).size,
    socs: new Set(reg.devices.map((d) => d.soc).filter(Boolean)).size,
    works: 0,
    tweaks: 0,
    fails: 0,
    fastestNpu: null,
  };
  for (const r of reg.results) {
    s[r.status]++;
    if (r.accelerator === 'NPU' && r.status !== 'fails' && r.p50ms != null && (!s.fastestNpu || r.p50ms < (s.fastestNpu.p50ms ?? Infinity))) {
      s.fastestNpu = r;
    }
  }
  return s;
}

/** Distinct, sorted option values for the filter controls. */
export function facets(rows: Row[]) {
  const uniq = (xs: string[]) => [...new Set(xs.filter(Boolean))].sort((a, b) => a.localeCompare(b));
  return {
    models: uniq(rows.map((r) => r.model)),
    devices: uniq(rows.map((r) => r.device)),
    socs: uniq(rows.map((r) => r.soc)),
    accelerators: uniq(rows.map((r) => r.accelerator)) as Accelerator[],
  };
}

export function formatMs(ms: number | null): string {
  if (ms == null) return '–';
  if (ms >= 1000) return `${(ms / 1000).toFixed(2)} s`;
  if (ms >= 100) return `${Math.round(ms)} ms`;
  if (ms >= 10) return `${Number(ms.toFixed(1))} ms`;
  return `${Number(ms.toFixed(2))} ms`;
}

/** Fetch the live registry from the hub's public endpoint. Throws on network errors, timeouts and bad answers. */
export async function fetchLiveRegistry(
  hub: string,
  opts: { timeoutMs?: number; fetchImpl?: typeof fetch; withModels?: boolean } = {},
): Promise<Registry> {
  const f = opts.fetchImpl ?? fetch;
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), opts.timeoutMs ?? 5000);
  try {
    const [res, models] = await Promise.all([
      f(`${hub}/public/v1/registry`, { signal: ctrl.signal, headers: { Accept: 'application/json' }, credentials: 'omit' }),
      opts.withModels === false
        ? Promise.resolve(null)
        : f(`${hub}/public/v1/registry/models`, { signal: ctrl.signal, headers: { Accept: 'application/json' }, credentials: 'omit' }).catch(() => null),
    ]);
    if (!res.ok) throw new Error(`registry: HTTP ${res.status}`);
    const body: unknown = await res.json();
    let extra: unknown[] = [];
    if (models && models.ok) extra = arr(obj(await models.json().catch(() => ({})))['models']);
    const reg = normalizeRegistry(body, extra);
    if (reg.results.length === 0) throw new Error('registry: empty answer');
    return reg;
  } finally {
    clearTimeout(timer);
  }
}
