// SPDX-License-Identifier: Apache-2.0

/**
 * The live demo's simulated hub: nodes built from the registry's measured numbers, and the routing rule the real
 * hub uses (server/internal/nodes): among online nodes that offer the model, prefer a loaded model, then the lowest
 * measured latency, then the fewest requests in flight. Results that fail are never routed to.
 */
import { formatMs, STATUS_LABEL, type Registry, type Status } from '../registry';

export interface NodeModel {
  status: Status;
  backend: string;
  /** Runner time on the accelerator (registry p50), if measured. */
  p50ms: number | null;
  /** End-to-end node time for one request (decode → answer), if measured. */
  requestMs?: number;
  tweaks?: string;
  notes?: string;
}

export interface SimNode {
  id: string;
  name: string;
  /** Short label, e.g. "Pixel 7 Pro · GPU". */
  label: string;
  kind: 'simulated' | 'browser';
  device: string;
  online: boolean;
  loaded: boolean;
  inFlight: number;
  models: Record<string, NodeModel>;
}

export interface Candidate {
  node: SimNode;
  modelId: string;
  m: NodeModel;
}

export interface Rejection {
  node: SimNode;
  reason: string;
}

export interface Decision {
  modelId: string;
  chosen: Candidate | null;
  ranked: Candidate[];
  rejected: Rejection[];
  explanation: string;
}

/** Model the visitor's own browser serves after "Join as a node". */
export const BROWSER_MODEL = 'mobilenetv2-12-int8';

export interface DemoModel {
  id: string;
  label: string;
  task: 'image-classification' | 'image-embedding';
}

export const DEMO_MODELS: DemoModel[] = [
  { id: 'efficientnet-lite4-int8', label: 'EfficientNet-Lite4 int8 · classify', task: 'image-classification' },
  { id: 'mobilenet-v2-int8', label: 'MobileNetV2 int8 · classify', task: 'image-classification' },
  { id: 'clip-l14-336', label: 'CLIP ViT-L/14-336 · embed', task: 'image-embedding' },
  { id: BROWSER_MODEL, label: 'MobileNetV2 ONNX · runs in your browser', task: 'image-classification' },
];

/** Measured end-to-end request times that the registry keeps in notes (TV: ~72 ms; phone: 1.65 s from the Mac). */
const REQUEST_MS: Record<string, number> = {
  'efficientnet-lite4-int8|TCL Smart TV Pro': 72,
  'clip-l14-336|Google Pixel 7 Pro': 1650,
};

function fromRegistry(reg: Registry, device: string): Record<string, NodeModel> {
  const out: Record<string, NodeModel> = {};
  // Per model, keep the best result: anything that runs beats a failure, then the lowest latency.
  const rank = (st: Status, p50: number | null) => (st === 'fails' ? 1e12 : (p50 ?? 1e9));
  for (const r of reg.results.filter((x) => x.device === device)) {
    const cur = out[r.model];
    if (cur && rank(cur.status, cur.p50ms) <= rank(r.status, r.p50ms)) continue;
    const m: NodeModel = { status: r.status, backend: r.backend, p50ms: r.p50ms };
    const req = REQUEST_MS[`${r.model}|${device}`];
    if (req != null) m.requestMs = req;
    if (r.tweaks) m.tweaks = r.tweaks;
    if (r.notes) m.notes = r.notes;
    out[r.model] = m;
  }
  return out;
}

/** The three simulated nodes of the demo, with numbers from the registry. */
export function simulatedNodes(reg: Registry): SimNode[] {
  return [
    {
      id: 'pixel',
      name: 'pixel-7-pro',
      label: 'Pixel 7 Pro · GPU',
      kind: 'simulated',
      device: 'Google Pixel 7 Pro',
      online: true,
      loaded: true,
      inFlight: 0,
      models: fromRegistry(reg, 'Google Pixel 7 Pro'),
    },
    {
      id: 'tv',
      name: 'living-room-tv',
      label: 'Living Room TV · NPU',
      kind: 'simulated',
      device: 'TCL Smart TV Pro',
      online: true,
      loaded: true,
      inFlight: 0,
      models: fromRegistry(reg, 'TCL Smart TV Pro'),
    },
    {
      id: 'mac',
      name: 'mac-studio',
      label: 'Mac · Apple Silicon',
      kind: 'simulated',
      device: 'Mac (Apple Silicon)',
      online: true,
      loaded: false,
      inFlight: 0,
      // A planned node runtime: it would offer CLIP, but there is no measured result yet.
      models: { 'clip-l14-336': { status: 'works', backend: 'planned (Apple Silicon runtime)', p50ms: null } },
    },
  ];
}

export function browserNode(p50ms: number, backend: string): SimNode {
  return {
    id: 'browser',
    name: 'this-browser',
    label: `Your browser · ${backend.includes('webgpu') ? 'WebGPU' : 'WASM'}`,
    kind: 'browser',
    device: 'This browser',
    online: true,
    loaded: true,
    inFlight: 0,
    models: { [BROWSER_MODEL]: { status: 'works', backend, p50ms, requestMs: p50ms } },
  };
}

function cmp(a: Candidate, b: Candidate): number {
  if (a.node.loaded !== b.node.loaded) return a.node.loaded ? -1 : 1;
  const la = a.m.p50ms ?? Infinity;
  const lb = b.m.p50ms ?? Infinity;
  if (la !== lb) return la - lb;
  if (a.node.inFlight !== b.node.inFlight) return a.node.inFlight - b.node.inFlight;
  return a.node.name.localeCompare(b.node.name);
}

export function route(nodes: SimNode[], modelId: string): Decision {
  const ranked: Candidate[] = [];
  const rejected: Rejection[] = [];
  for (const node of nodes) {
    const m = node.models[modelId];
    if (!node.online) {
      rejected.push({ node, reason: 'offline' });
    } else if (!m) {
      rejected.push({ node, reason: 'does not have this model' });
    } else if (m.status === 'fails') {
      rejected.push({ node, reason: `fails here${m.notes ? `: ${m.notes}` : ''}` });
    } else if (m.p50ms == null) {
      rejected.push({ node, reason: 'no measured result yet, so the router does not trust it' });
    } else {
      ranked.push({ node, modelId, m });
    }
  }
  ranked.sort(cmp);
  const chosen = ranked[0] ?? null;
  return { modelId, chosen, ranked, rejected, explanation: explain(modelId, chosen, ranked) };
}

export function explain(modelId: string, chosen: Candidate | null, ranked: Candidate[]): string {
  if (!chosen) return `No online node can run ${modelId}. The hub answers 404 and the client falls back.`;
  const { node, m } = chosen;
  const status = m.status === 'works' ? 'works' : 'works with tweaks';
  const req = m.requestMs != null && m.requestMs !== m.p50ms ? ` (~${formatMs(m.requestMs)} per request)` : '';
  let s = `${node.label} chosen: ${modelId} ${status} on ${m.backend}, ${formatMs(m.p50ms)}${req}.`;
  const next = ranked[1];
  if (next) s += ` Next best: ${next.node.label} at ${formatMs(next.m.p50ms)}.`;
  return s;
}

/** The hub's answer when no online node offers the model (noModel in server/internal/server/native.go). */
export function noModelAnswer(modelId: string): string {
  const message = `no model "${modelId}" available to this token; list the models this key can use with GET /v1/models`;
  return `404 ${JSON.stringify({ error: { code: 'model_not_found', message } })}`;
}

export function statusText(m: NodeModel): string {
  return STATUS_LABEL[m.status];
}
