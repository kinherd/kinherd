// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import { fetchMarket, normalizeMarket } from '../src/lib/market';

const answer = (status: number, body: unknown) =>
  (async () => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })) as unknown as typeof fetch;

describe('fetchMarket', () => {
  it('treats 403 market_disabled as "not open yet", not as an error', async () => {
    const s = await fetchMarket('https://hub', {
      fetchImpl: answer(403, { error: { code: 'market_disabled', message: 'the marketplace is off on this hub' } }),
    });
    expect(s.kind).toBe('disabled');
  });

  it('reads an open market', async () => {
    const s = await fetchMarket('https://hub', {
      fetchImpl: answer(200, {
        models: [{ model: 'clip', version: '1', task: 'embed', listings: 2, minPrice: 0.0025, medianPrice: 0.003, maxPrice: 0.004, deviceClasses: { npu: 2 }, p50msMin: 30 }],
        feePercent: 10,
        currency: 'credits',
      }),
    });
    expect(s).toMatchObject({ kind: 'open', feePercent: 10, models: [{ model: 'clip', listings: 2, minPrice: 0.0025, deviceClasses: { npu: 2 }, p50msMax: null }] });
  });

  it('reports other answers and failures as unavailable', async () => {
    expect((await fetchMarket('https://hub', { fetchImpl: answer(403, { error: { code: 'forbidden' } }) })).kind).toBe('unavailable');
    expect((await fetchMarket('https://hub', { fetchImpl: answer(404, { error: { code: 'not_found' } }) })).kind).toBe('unavailable');
    expect((await fetchMarket('https://hub', { fetchImpl: answer(429, {}) })).kind).toBe('unavailable');
    const down = (async () => {
      throw new TypeError('Failed to fetch');
    }) as unknown as typeof fetch;
    expect(await fetchMarket('https://hub', { fetchImpl: down })).toEqual({ kind: 'unavailable', reason: 'not reachable' });
  });

  it('rejects a body without models', () => {
    expect(normalizeMarket({ nope: true }).kind).toBe('unavailable');
  });
});
