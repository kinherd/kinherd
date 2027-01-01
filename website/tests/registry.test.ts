// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import seed from '../src/data/registry.snapshot.json';
import {
  acceleratorOf,
  facets,
  fetchLiveRegistry,
  filterRows,
  formatMs,
  normalizeRegistry,
  normStatus,
  slugify,
  sortRows,
  stats,
  toRows,
} from '../src/lib/registry';
import { rowHtml } from '../src/pages/registry/_table';

const reg = normalizeRegistry(seed);
const rows = toRows(reg);

describe('normalizeRegistry', () => {
  it('reads the seed snapshot', () => {
    expect(reg.results.length).toBe(seed.results.length);
    expect(reg.devices.map((d) => d.name)).toContain('TCL Smart TV Pro');
    const lite4 = reg.results.find((r) => r.model === 'efficientnet-lite4-int8');
    expect(lite4).toMatchObject({ status: 'tweaks', p50ms: 22, accelerator: 'NPU', device: 'TCL Smart TV Pro' });
    expect(lite4?.tweaks).toMatch(/memory-mapped buffer/);
  });

  it('reads the public endpoint shape (device objects) and derives devices', () => {
    const live = normalizeRegistry({
      results: [
        {
          model: 'm1', version: '1', backend: 'litert-gpu', status: 'ok', p50ms: 10, p95ms: null, date: '2026-11-18T00:00:00Z', source: 'auto',
          device: { name: 'Acme Phone', manufacturer: 'Acme', model: 'Phone', soc: 'X1', os: 'Android', ramMB: 4096, accelerators: ['gpu'] },
        },
      ],
      count: 1,
    });
    expect(live.devices).toHaveLength(1);
    expect(live.devices[0]).toMatchObject({ name: 'Acme Phone', soc: 'X1', slug: 'acme-phone' });
    expect(live.results[0]).toMatchObject({ status: 'works', accelerator: 'GPU', date: '2026-11-18', device: 'Acme Phone' });
    expect(live.models.map((m) => m.id)).toEqual(['m1']);
  });

  it('drops malformed entries instead of throwing', () => {
    const r = normalizeRegistry({ results: [null, 3, { model: 'x' }, { model: 'y', status: 'nope', device: 'd' }, { status: 'works', device: 'd' }] });
    expect(r.results).toHaveLength(0);
    expect(normalizeRegistry('garbage').results).toEqual([]);
  });
});

describe('helpers', () => {
  it('normalises statuses like the hub', () => {
    expect(normStatus('Works_With_Tweaks')).toBe('tweaks');
    expect(normStatus('broken')).toBe('fails');
    expect(normStatus('maybe')).toBeNull();
  });
  it('classifies backends', () => {
    expect(acceleratorOf('nnapi:mtk-mdla_shim')).toBe('NPU');
    expect(acceleratorOf('gpu (Mali-G52 delegate)')).toBe('GPU');
    expect(acceleratorOf('interpreter-xnnpack')).toBe('CPU');
    expect(acceleratorOf('')).toBe('Unknown');
  });
  it('formats latencies', () => {
    expect(formatMs(1450)).toBe('1.45 s');
    expect(formatMs(22)).toBe('22 ms');
    expect(formatMs(9.4)).toBe('9.4 ms');
    expect(formatMs(0.78)).toBe('0.78 ms');
    expect(formatMs(1)).toBe('1 ms');
    expect(formatMs(11.25)).toBe('11.3 ms');
    expect(formatMs(null)).toBe('–');
  });
  it('slugifies device names', () => {
    expect(slugify('Google Pixel 7 Pro')).toBe('google-pixel-7-pro');
  });
});

describe('filterRows', () => {
  it('filters by status, device, accelerator and SoC', () => {
    expect(filterRows(rows, { status: 'fails' }).every((r) => r.status === 'fails')).toBe(true);
    expect(filterRows(rows, { status: 'fails' }).length).toBe(3);
    expect(filterRows(rows, { device: 'Google Pixel 7 Pro' }).length).toBe(3);
    expect(filterRows(rows, { accelerator: 'GPU', status: 'works' }).map((r) => r.model)).toEqual(['clip-l14-336']);
    expect(filterRows(rows, { soc: 'MediaTek MT9689' }).every((r) => r.device === 'TCL Smart TV Pro')).toBe(true);
  });
  it('searches across notes and tweaks with all terms', () => {
    expect(filterRows(rows, { q: 'fp16' }).map((r) => r.model)).toContain('mobilenet-v2-fp32');
    expect(filterRows(rows, { q: 'selinux lite4' }).map((r) => r.model)).toEqual(['efficientnet-lite4-int8']);
    expect(filterRows(rows, { q: 'no-such-thing' })).toEqual([]);
  });
});

describe('sortRows', () => {
  it('sorts by latency with unmeasured rows last in both directions', () => {
    const asc = sortRows(rows, 'p50ms', 'asc');
    expect(asc[0]?.p50ms).toBe(0.78);
    expect(asc.at(-1)?.p50ms).toBeNull();
    const desc = sortRows(rows, 'p50ms', 'desc');
    expect(desc[0]?.p50ms).toBe(1450);
    expect(desc.at(-1)?.p50ms).toBeNull();
  });
  it('sorts by status works → tweaks → fails', () => {
    const s = sortRows(rows, 'status').map((r) => r.status);
    expect(s.indexOf('fails')).toBeGreaterThan(s.lastIndexOf('works'));
  });
  it('does not mutate its input', () => {
    const before = rows.map((r) => r.model);
    sortRows(rows, 'model', 'desc');
    expect(rows.map((r) => r.model)).toEqual(before);
  });
});

describe('rowHtml', () => {
  it('shows model, device, accelerator, status and latency', () => {
    const tr = document.createElement('tbody');
    tr.innerHTML = rowHtml(rows.find((r) => r.model === 'efficientnet-lite4-int8')!);
    expect(tr.querySelectorAll('td')).toHaveLength(6);
    for (const text of ['efficientnet-lite4-int8', 'TCL Smart TV Pro', 'NPU', 'Works with tweaks', '22 ms', 'Tweak: ']) expect(tr).toHaveTextContent(text);
  });
  it('writes what a hub sends as text, never as markup', () => {
    const evil = '"><img src=x onerror=alert(1)>';
    const tbody = document.createElement('tbody');
    tbody.innerHTML = rowHtml({ ...rows[0]!, model: evil, device: evil, deviceSlug: evil, soc: evil, backend: evil, task: evil, tweaks: evil, notes: evil });
    expect(tbody.querySelector('img')).toBeNull();
    expect(tbody.querySelector('a')).toHaveTextContent(evil);
  });
});

describe('stats and facets', () => {
  it('counts the snapshot', () => {
    const s = stats(reg);
    expect(s).toMatchObject({ results: 11, models: 7, devices: 2, works: 6, tweaks: 2, fails: 3 });
    expect(s.fastestNpu?.p50ms).toBe(0.78);
  });
  it('lists facet values', () => {
    const f = facets(rows);
    expect(f.devices).toEqual(['Google Pixel 7 Pro', 'TCL Smart TV Pro']);
    expect(f.accelerators).toContain('NPU');
  });
});

describe('fetchLiveRegistry', () => {
  it('normalises the hub answer', async () => {
    const fake = (async (url: string) =>
      new Response(
        JSON.stringify(
          url.endsWith('/models')
            ? { models: [{ id: 'm', version: '1', license: 'MIT' }] }
            : { results: [{ model: 'm', version: '1', device: { manufacturer: 'A', model: 'B' }, backend: 'cpu', status: 'works', p50ms: 3, date: '2026-11-18' }] },
        ),
        { status: 200 },
      )) as unknown as typeof fetch;
    const r = await fetchLiveRegistry('https://hub', { fetchImpl: fake });
    expect(r.results[0]?.device).toBe('A B');
    expect(r.models[0]?.license).toBe('MIT');
  });
  it('rejects on HTTP errors and empty answers', async () => {
    const err = (async () => new Response('{}', { status: 503 })) as unknown as typeof fetch;
    await expect(fetchLiveRegistry('https://hub', { fetchImpl: err, withModels: false })).rejects.toThrow(/503/);
    const empty = (async () => new Response('{"results":[]}', { status: 200 })) as unknown as typeof fetch;
    await expect(fetchLiveRegistry('https://hub', { fetchImpl: empty, withModels: false })).rejects.toThrow(/empty/);
  });
});
