// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from 'react';
import { fetchMarket, type MarketStatus as Status } from '../../lib/market';

interface Props {
  hub: string;
}

type State = { kind: 'checking' } | Status;

const pill = 'inline-flex items-center gap-2 rounded px-2 py-0.5 text-xs font-medium';

/**
 * Live marketplace status from the hub. The server-rendered (and no-JS) state is "not open yet", which is the plan for
 * the beta; the island then confirms it, or shows what is listed once the hub turns the market on.
 */
export default function MarketStatus({ hub }: Props) {
  const [state, setState] = useState<State>({ kind: 'checking' });

  useEffect(() => {
    let alive = true;
    void fetchMarket(hub).then((s) => alive && setState(s));
    return () => {
      alive = false;
    };
  }, [hub]);

  if (state.kind === 'open') {
    const n = state.models.length;
    const listings = state.models.reduce((a, m) => a + m.listings, 0);
    return (
      <div role="status" data-testid="market-status" data-state="open" className="mt-6">
        <p className={`${pill} bg-works-bg text-works`}>
          Marketplace open: {n} {n === 1 ? 'model' : 'models'} on {listings} {listings === 1 ? 'listing' : 'listings'}
        </p>
        {n > 0 && (
          <ul className="mt-3 space-y-1 text-sm text-muted">
            {state.models.slice(0, 5).map((m) => (
              <li key={m.model}>
                <span className="font-mono text-fg">{m.model}</span>: from {m.minPrice} {state.currency} per request
              </li>
            ))}
          </ul>
        )}
      </div>
    );
  }

  // checking, disabled and unavailable all read "not open yet": that is the plan for the beta. Only the note differs.
  const note =
    state.kind === 'disabled'
      ? 'Confirmed by the hub: requests run only on your own devices.'
      : state.kind === 'unavailable'
        ? 'We could not check the live status just now.'
        : '';
  return (
    <div role="status" aria-live="polite" data-testid="market-status" data-state={state.kind} className="mt-6 flex flex-wrap items-center gap-x-3 gap-y-1">
      <p className={`${pill} bg-tweaks-bg text-tweaks`}>Marketplace not open yet: not available in the beta</p>
      {note && <p className="text-xs text-muted">{note}</p>}
    </div>
  );
}
