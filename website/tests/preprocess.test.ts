// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import { centerSquare, median, softmax, toNchw, topK } from '../src/lib/sandbox/preprocess';

describe('preprocess', () => {
  it('centre-crops landscape and portrait images', () => {
    expect(centerSquare(640, 480)).toEqual({ sx: 80, sy: 0, side: 480 });
    expect(centerSquare(300, 500)).toEqual({ sx: 0, sy: 100, side: 300 });
  });
  it('packs RGBA into normalised NCHW planes', () => {
    const px = new Uint8ClampedArray([255, 0, 0, 255, 0, 255, 0, 255, 0, 0, 255, 255, 255, 255, 255, 255]); // 2×2
    const t = toNchw(px, 2, [0.5, 0.5, 0.5], [0.5, 0.5, 0.5]);
    expect(Array.from(t)).toEqual([1, -1, -1, 1, -1, 1, -1, 1, -1, -1, 1, 1]);
    expect(() => toNchw(new Uint8Array(3), 2, [0, 0, 0], [1, 1, 1])).toThrow();
  });
  it('softmax sums to one and is stable for large logits', () => {
    const p = softmax([1000, 1001, 1002]);
    expect(p.reduce((a, b) => a + b, 0)).toBeCloseTo(1, 6);
    expect(p[2]).toBeGreaterThan(p[1]!);
  });
  it('returns the top k labels in order', () => {
    expect(topK([0.1, 0.7, 0.2], ['a', 'b', 'c'], 2)).toEqual([
      { index: 1, label: 'b', score: 0.7 },
      { index: 2, label: 'c', score: 0.2 },
    ]);
  });
  it('computes the median', () => {
    expect(median([3, 1, 2])).toBe(2);
    expect(median([4, 1, 2, 3])).toBe(2.5);
    expect(Number.isNaN(median([]))).toBe(true);
  });
});
