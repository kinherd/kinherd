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

/** The runtime's version and the size of its WebAssembly file (astro.config.ts; copied to /ort/ by scripts/copy-ort.mjs). */
declare const __ORT_VERSION__: string;
declare const __ORT_BYTES__: number;

export interface Classification {
  labels: Label[];
  /** Pre-processing (canvas → tensor), ms. */
  prepMs: number;
  /** session.run, ms. */
  inferMs: number;
  totalMs: number;
}

/** `loaded` of `total` bytes: runtime and model together, both uncompressed. */
export type LoadProgress = { stage: 'download'; loaded: number; total: number } | { stage: 'warmup' };

export const MODEL = meta;

let ort: Ort | null = null;
let session: Session | null = null;
let labels: string[] | null = null;
let backendName = 'onnxruntime-web (wasm)';
let warmMs: number[] = [];

/** Download a file of a known size. (Content-Length would be the compressed size.) */
async function download(url: string, size: number, signal: AbortSignal, onBytes: (n: number) => void): Promise<Uint8Array> {
  const res = await fetch(url, { credentials: 'omit', signal });
  if (!res.ok || !res.body) throw new Error(`could not download ${url} (HTTP ${res.status})`);
  const buf = new Uint8Array(size);
  const reader = res.body.getReader();
  let loaded = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    if (loaded + value.length > size) throw new Error(`${url} is larger than expected`);
    buf.set(value, loaded);
    loaded += value.length;
    onBytes(value.length);
  }
  if (loaded !== size) throw new Error(`the download of ${url} was cut off`);
  return buf;
}

async function sha256Hex(buf: Uint8Array): Promise<string> {
  const d = await crypto.subtle.digest('SHA-256', buf as BufferSource);
  return [...new Uint8Array(d)].map((b) => b.toString(16).padStart(2, '0')).join('');
}

/** Load runtime + model + labels, verify the model's SHA-256 (like the gateway does) and warm up. */
export async function loadClassifier(onProgress: (p: LoadProgress) => void = () => {}): Promise<{ backend: string; p50ms: number }> {
  if (session && labels) return { backend: backendName, p50ms: median(warmMs) };
  const total = __ORT_BYTES__ + meta.sizeBytes;
  let loaded = 0;
  const onBytes = (n: number) => {
    loaded += n;
    onProgress({ stage: 'download', loaded, total });
  };
  onBytes(0);
  const folder = `/ort/${__ORT_VERSION__}/`;
  const abort = new AbortController();
  const [runtime, wasm, model, lbl] = await Promise.all([
    import('onnxruntime-web/wasm'),
    download(`${folder}ort.bin`, __ORT_BYTES__, abort.signal, onBytes),
    download(`/models/${meta.file}`, meta.sizeBytes, abort.signal, onBytes),
    import('../../data/imagenet-labels.json').then((m) => m.default as string[]),
  ]).catch((e: unknown) => {
    abort.abort(); // the other download must not go on reporting progress
    throw e;
  });
  const digest = await sha256Hex(model);
  if (digest !== meta.sha256) throw new Error('the downloaded model does not match its pinned SHA-256; refusing to run it');
  ort = runtime;
  ort.env.wasm.wasmBinary = wasm;
  ort.env.wasm.wasmPaths = folder; // the small .mjs loader next to it
  ort.env.wasm.numThreads = 1; // no cross-origin isolation needed; keeps the page's CSP and headers simple
  ort.env.wasm.proxy = false;
  onProgress({ stage: 'warmup' });
  labels = lbl;
  session = await ort.InferenceSession.create(model, { executionProviders: ['wasm'], graphOptimizationLevel: 'all' });
  delete ort.env.wasm.wasmBinary; // compiled by now: let go of the 14 MB
  backendName = 'onnxruntime-web (wasm, 1 thread)';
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
  return { backend: backendName, p50ms: median(warmMs) };
}

async function runTensor(data: Float32Array): Promise<Float32Array> {
  const s = session!;
  const size = meta.inputSize;
  const input = new ort!.Tensor('float32', data, [1, 3, size, size]);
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
