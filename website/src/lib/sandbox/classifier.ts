// SPDX-License-Identifier: Apache-2.0

/**
 * The in-browser node: ONNX Runtime Web (WebAssembly) running MobileNetV2 on the visitor's own CPU.
 * Everything is lazy-loaded on "Join as a node" and served from this site (/ort/, /models/). The image is read from
 * a local canvas and never sent anywhere.
 */
import meta from '../../data/sandbox-model.json';
import { centerSquare, median, softmax, toNchw, topK, type Label } from './preprocess';

type Ort = typeof import('onnxruntime-web/wasm');
type Session = import('onnxruntime-web/wasm').InferenceSession;

export interface Classification {
  labels: Label[];
  /** Pre-processing (canvas → tensor), ms. */
  prepMs: number;
  /** session.run, ms. */
  inferMs: number;
  totalMs: number;
}

export interface LoadProgress {
  stage: 'runtime' | 'model' | 'warmup' | 'ready';
  loaded?: number;
  total?: number;
}

export const MODEL = meta;

let ortP: Promise<Ort> | null = null;
let session: Session | null = null;
let labels: string[] | null = null;
let backendName = 'onnxruntime-web (wasm)';
let warmMs: number[] = [];

async function fetchWithProgress(url: string, onProgress: (loaded: number, total: number) => void): Promise<Uint8Array> {
  const res = await fetch(url, { credentials: 'omit' });
  if (!res.ok || !res.body) throw new Error(`could not download the model (HTTP ${res.status})`);
  const total = Number(res.headers.get('Content-Length')) || meta.sizeBytes;
  const reader = res.body.getReader();
  const chunks: Uint8Array[] = [];
  let loaded = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    loaded += value.length;
    onProgress(loaded, total);
  }
  const buf = new Uint8Array(loaded);
  let off = 0;
  for (const c of chunks) {
    buf.set(c, off);
    off += c.length;
  }
  return buf;
}

async function sha256Hex(buf: Uint8Array): Promise<string> {
  const d = await crypto.subtle.digest('SHA-256', buf as BufferSource);
  return [...new Uint8Array(d)].map((b) => b.toString(16).padStart(2, '0')).join('');
}

/** Load runtime + model + labels, verify the model's SHA-256 (like the gateway does) and warm up. */
export async function loadClassifier(onProgress: (p: LoadProgress) => void = () => {}): Promise<{ backend: string; p50ms: number }> {
  if (session && labels) return { backend: backendName, p50ms: median(warmMs) };
  onProgress({ stage: 'runtime' });
  ortP ??= import('onnxruntime-web/wasm');
  const ort = await ortP;
  ort.env.wasm.wasmPaths = '/ort/';
  ort.env.wasm.numThreads = 1; // no cross-origin isolation needed; keeps the page's CSP and headers simple
  ort.env.wasm.proxy = false;
  const [model, lbl] = await Promise.all([
    fetchWithProgress(`/models/${meta.file}`, (loaded, total) => onProgress({ stage: 'model', loaded, total })),
    import('../../data/imagenet-labels.json').then((m) => m.default as string[]),
  ]);
  const digest = await sha256Hex(model);
  if (digest !== meta.sha256) throw new Error('the downloaded model does not match its pinned SHA-256; refusing to run it');
  labels = lbl;
  session = await ort.InferenceSession.create(model, { executionProviders: ['wasm'], graphOptimizationLevel: 'all' });
  backendName = 'onnxruntime-web (wasm, 1 thread)';
  onProgress({ stage: 'warmup' });
  // Benchmark like a real node does: a few runs on a neutral image, p50 of the runner time.
  const size = meta.inputSize;
  const grey = new Uint8ClampedArray(size * size * 4).fill(128);
  warmMs = [];
  for (let i = 0; i < 5; i++) {
    const t0 = performance.now();
    await runTensor(toNchw(grey, size, meta.mean, meta.std));
    warmMs.push(performance.now() - t0);
  }
  warmMs.shift(); // the first run includes kernel set-up
  onProgress({ stage: 'ready' });
  return { backend: backendName, p50ms: median(warmMs) };
}

async function runTensor(data: Float32Array): Promise<Float32Array> {
  const ort = await ortP!;
  const s = session!;
  const size = meta.inputSize;
  const input = new ort.Tensor('float32', data, [1, 3, size, size]);
  const out = await s.run({ [s.inputNames[0]!]: input });
  const t = out[s.outputNames[0]!];
  if (!t) throw new Error('model returned no output');
  return t.data as Float32Array;
}

/** Classify an image element or bitmap: centre crop, 224×224, ImageNet normalisation, softmax, top-5. */
export async function classify(img: CanvasImageSource & { width: number; height: number }, k = 5): Promise<Classification> {
  if (!session || !labels) throw new Error('classifier not loaded');
  const t0 = performance.now();
  const size = meta.inputSize;
  const w = 'naturalWidth' in img ? (img as HTMLImageElement).naturalWidth : img.width;
  const h = 'naturalHeight' in img ? (img as HTMLImageElement).naturalHeight : img.height;
  const { sx, sy, side } = centerSquare(w, h);
  const canvas = document.createElement('canvas');
  canvas.width = size;
  canvas.height = size;
  const ctx = canvas.getContext('2d', { willReadFrequently: true });
  if (!ctx) throw new Error('canvas unavailable');
  ctx.drawImage(img, sx, sy, side, side, 0, 0, size, size);
  const px = ctx.getImageData(0, 0, size, size).data;
  const tensor = toNchw(px, size, meta.mean, meta.std);
  const t1 = performance.now();
  const logits = await runTensor(tensor);
  const t2 = performance.now();
  const labelsOut = topK(softmax(logits), labels, k);
  const t3 = performance.now();
  return { labels: labelsOut, prepMs: t1 - t0, inferMs: t2 - t1, totalMs: t3 - t0 };
}
