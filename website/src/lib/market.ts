// SPDX-License-Identifier: Apache-2.0

/**
 * The hub's public market summary, `GET {hub}/public/v1/market` (docs/MARKETPLACE.md).
 *
 * While the cross-owner marketplace is off (AIGW_MARKETPLACE=off, the default) the hub answers
 * `403 {"error":{"code":"market_disabled",...}}`. That is a state, not an error: the site shows "not open yet".
 */

export interface MarketModel {
  model: string;
  version: string;
  task: string;
  listings: number;
  minPrice: number;
  medianPrice: number;
  maxPrice: number;
  deviceClasses: Record<string, number>;
  p50msMin: number | null;
  p50msMax: number | null;
}

export type MarketStatus =
  /** The marketplace is switched off on the hub (403 market_disabled). */
  | { kind: 'disabled'; message: string }
  | { kind: 'open'; models: MarketModel[]; feePercent: number | null; currency: string }
  /** Could not tell: network/CORS failure, timeout, rate limit, an older hub without the endpoint, a bad answer. */
  | { kind: 'unavailable'; reason: string };

const num = (v: unknown): number | null => (typeof v === 'number' && Number.isFinite(v) ? v : typeof v === 'string' && v.trim() !== '' && Number.isFinite(Number(v)) ? Number(v) : null);
const str = (v: unknown): string => (typeof v === 'string' ? v : '');
const isObj = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null && !Array.isArray(v);

/** The `error.code` of a hub error body, if any. */
export function errorCode(body: unknown): string {
  return isObj(body) && isObj(body['error']) ? str(body['error']['code']) : '';
}

export function normalizeMarket(body: unknown): MarketStatus {
  if (!isObj(body) || !Array.isArray(body['models'])) return { kind: 'unavailable', reason: 'unexpected answer' };
  const models: MarketModel[] = body['models'].filter(isObj).map((m) => ({
    model: str(m['model']),
    version: str(m['version']),
    task: str(m['task']),
    listings: num(m['listings']) ?? 0,
    minPrice: num(m['minPrice']) ?? 0,
    medianPrice: num(m['medianPrice']) ?? 0,
    maxPrice: num(m['maxPrice']) ?? 0,
    deviceClasses: isObj(m['deviceClasses'])
      ? Object.fromEntries(Object.entries(m['deviceClasses']).flatMap(([k, v]) => (num(v) == null ? [] : [[k, num(v) as number]])))
      : {},
    p50msMin: num(m['p50msMin']),
    p50msMax: num(m['p50msMax']),
  }));
  return { kind: 'open', models: models.filter((m) => m.model), feePercent: num(body['feePercent']), currency: str(body['currency']) || 'credits' };
}

/** Ask the hub whether the marketplace is open. Never throws. */
export async function fetchMarket(hub: string, opts: { timeoutMs?: number; fetchImpl?: typeof fetch } = {}): Promise<MarketStatus> {
  const f = opts.fetchImpl ?? fetch;
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), opts.timeoutMs ?? 5000);
  try {
    const res = await f(`${hub}/public/v1/market`, { signal: ctrl.signal, headers: { Accept: 'application/json' }, credentials: 'omit' });
    const body: unknown = await res.json().catch(() => null);
    if (res.status === 403 && errorCode(body) === 'market_disabled') {
      return { kind: 'disabled', message: 'The marketplace is not open yet. Requests run only on your own devices.' };
    }
    if (!res.ok) return { kind: 'unavailable', reason: `HTTP ${res.status}` };
    return normalizeMarket(body);
  } catch {
    return { kind: 'unavailable', reason: 'not reachable' };
  } finally {
    clearTimeout(timer);
  }
}
