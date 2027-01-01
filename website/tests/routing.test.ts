// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import seed from '../src/data/registry.snapshot.json';
import { normalizeRegistry } from '../src/lib/registry';
import { BROWSER_MODEL, browserNode, noModelAnswer, route, simulatedNodes, type SimNode } from '../src/lib/sandbox/routing';
import { visualRunMs } from '../src/components/react/Sandbox';
import { layout } from '../src/components/react/FlowDiagram';

const reg = normalizeRegistry(seed);
const nodes = () => simulatedNodes(reg);
const off = (ns: SimNode[], id: string) => ns.map((n) => (n.id === id ? { ...n, online: false } : n));

describe('simulated nodes', () => {
  it('take their numbers from the registry', () => {
    const [pixel, tv, mac] = nodes();
    expect(pixel?.label).toBe('Pixel 7 Pro · GPU');
    expect(pixel?.models['clip-l14-336']).toMatchObject({ status: 'works', p50ms: 1450, requestMs: 1650 });
    expect(tv?.models['efficientnet-lite4-int8']).toMatchObject({ status: 'tweaks', p50ms: 22, requestMs: 72 });
    // best of several results per model: a working fp16 result beats the failure
    expect(tv?.models['mobilenet-v2-fp32']).toMatchObject({ status: 'tweaks', p50ms: 11.2 });
    // the fastest of the Pixel's two MobileNet results (NNAPI 0.78 ms over CPU 7 ms)
    expect(pixel?.models['mobilenet-v2-int8']?.p50ms).toBe(0.78);
    expect(mac?.models['clip-l14-336']?.p50ms).toBeNull();
  });
});

describe('route', () => {
  it('sends EfficientNet-Lite4 to the TV NPU and explains why', () => {
    const d = route(nodes(), 'efficientnet-lite4-int8');
    expect(d.chosen?.node.id).toBe('tv');
    expect(d.explanation).toBe(
      'Living Room TV · NPU chosen: efficientnet-lite4-int8 works with tweaks on nnapi:mtk-mdla_shim, 22 ms (~72 ms per request).',
    );
    expect(d.rejected.map((r) => [r.node.id, r.reason])).toEqual([
      ['pixel', 'does not have this model'],
      ['mac', 'does not have this model'],
    ]);
  });

  it('picks the lowest measured latency among nodes that have the model', () => {
    const d = route(nodes(), 'mobilenet-v2-int8');
    expect(d.chosen?.node.id).toBe('pixel');
    expect(d.ranked.map((c) => c.node.id)).toEqual(['pixel', 'tv']);
    expect(d.explanation).toMatch(/Next best: Living Room TV · NPU at 4.4 ms/);
  });

  it('never routes to a node where the model fails, and distrusts unmeasured nodes', () => {
    const d = route(nodes(), 'clip-l14-336');
    expect(d.chosen?.node.id).toBe('pixel');
    expect(d.rejected.find((r) => r.node.id === 'mac')?.reason).toMatch(/no measured result/);
    const b16 = route(nodes(), 'clip-vit-b16');
    expect(b16.chosen).toBeNull();
    expect(b16.rejected.find((r) => r.node.id === 'tv')?.reason).toMatch(/^fails here: fp32, 330 MB/);
  });

  it('fails over when the best node goes offline', () => {
    const d = route(off(nodes(), 'pixel'), 'mobilenet-v2-int8');
    expect(d.chosen?.node.id).toBe('tv');
    expect(d.rejected.find((r) => r.node.id === 'pixel')?.reason).toBe('offline');
  });

  it('answers 404 model_not_found in the words of the hub when nobody can serve the model', () => {
    const d = route(off(nodes(), 'tv'), 'efficientnet-lite4-int8');
    expect(d.chosen).toBeNull();
    expect(d.explanation).toBe('No online node can run efficientnet-lite4-int8. The hub answers 404 and the client falls back.');
    const hub = readFileSync(join(process.cwd(), '../server/internal/server/native.go'), 'utf8');
    const text = /func noModel\(id string\) string \{\s*return fmt\.Sprintf\("([^"]+)", id\)/.exec(hub)?.[1];
    expect(text).toBeDefined();
    const answer = noModelAnswer('m');
    expect(answer.slice(0, 4)).toBe('404 ');
    expect(JSON.parse(answer.slice(4))).toEqual({ error: { code: 'model_not_found', message: text?.replace('%q', '"m"') } });
  });

  it('prefers loaded nodes, then fewer in flight', () => {
    const a = { ...browserNode(5, 'wasm'), id: 'a', name: 'a', loaded: false };
    const b = { ...browserNode(9, 'wasm'), id: 'b', name: 'b' };
    expect(route([a, b], BROWSER_MODEL).chosen?.node.id).toBe('b');
    const c = { ...browserNode(5, 'wasm'), id: 'c', name: 'c', inFlight: 2 };
    const d = { ...browserNode(5, 'wasm'), id: 'd', name: 'd', inFlight: 0 };
    expect(route([c, d], BROWSER_MODEL).chosen?.node.id).toBe('d');
  });

  it('routes the browser model only to the browser node', () => {
    const d = route([...nodes(), browserNode(28.2, 'onnxruntime-web (wasm, 1 thread)')], BROWSER_MODEL);
    expect(d.chosen?.node.kind).toBe('browser');
    expect(d.chosen?.node.label).toBe('Your browser · WASM');
  });
});

describe('presentation helpers', () => {
  it('clamps the visual run time', () => {
    expect(visualRunMs(0.78)).toBe(450);
    expect(visualRunMs(1650)).toBe(1600);
    expect(visualRunMs(72)).toBe(450);
    expect(visualRunMs(900)).toBe(900);
  });
  it('lays out nodes without overlap in both orientations', () => {
    for (const vertical of [false, true]) {
      const L = layout(vertical, 4);
      for (const n of L.nodes) {
        expect(n.x + n.w).toBeLessThanOrEqual(L.W);
        expect(n.y + n.h).toBeLessThanOrEqual(L.H);
      }
      for (let i = 1; i < L.nodes.length; i++) {
        const a = L.nodes[i - 1]!;
        const b = L.nodes[i]!;
        const overlap = a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;
        expect(overlap).toBe(false);
      }
    }
  });
});
