// SPDX-License-Identifier: Apache-2.0

/** Pure image pre/post-processing for the in-browser classifier (ImageNet MobileNetV2 conventions). */

/** Source rectangle of the centre square crop of a w×h image. */
export function centerSquare(w: number, h: number): { sx: number; sy: number; side: number } {
  const side = Math.min(w, h);
  return { sx: Math.floor((w - side) / 2), sy: Math.floor((h - side) / 2), side };
}

/**
 * RGBA pixels (size×size, row-major) → NCHW float32: (v/255 − mean) / std per channel.
 */
export function toNchw(rgba: Uint8ClampedArray | Uint8Array, size: number, mean: readonly number[], std: readonly number[]): Float32Array {
  const n = size * size;
  if (rgba.length < n * 4) throw new Error(`expected ${n * 4} bytes of RGBA, got ${rgba.length}`);
  const out = new Float32Array(3 * n);
  for (let i = 0; i < n; i++) {
    for (let c = 0; c < 3; c++) {
      out[c * n + i] = ((rgba[i * 4 + c] ?? 0) / 255 - (mean[c] ?? 0)) / (std[c] ?? 1);
    }
  }
  return out;
}

export function softmax(logits: ArrayLike<number>): Float32Array {
  let max = -Infinity;
  for (let i = 0; i < logits.length; i++) max = Math.max(max, logits[i] ?? -Infinity);
  const out = new Float32Array(logits.length);
  let sum = 0;
  for (let i = 0; i < logits.length; i++) {
    const e = Math.exp((logits[i] ?? 0) - max);
    out[i] = e;
    sum += e;
  }
  for (let i = 0; i < out.length; i++) out[i] = (out[i] ?? 0) / sum;
  return out;
}

export interface Label {
  index: number;
  label: string;
  score: number;
}

export function topK(probs: ArrayLike<number>, labels: readonly string[], k = 5): Label[] {
  const idx = Array.from({ length: probs.length }, (_, i) => i);
  idx.sort((a, b) => (probs[b] ?? 0) - (probs[a] ?? 0));
  return idx.slice(0, k).map((i) => ({ index: i, label: labels[i] ?? `class ${i}`, score: probs[i] ?? 0 }));
}

/** Median of a list of numbers (for the browser's p50). */
export function median(xs: number[]): number {
  if (xs.length === 0) return NaN;
  const s = [...xs].sort((a, b) => a - b);
  const m = Math.floor(s.length / 2);
  return s.length % 2 ? (s[m] as number) : ((s[m - 1] as number) + (s[m] as number)) / 2;
}
