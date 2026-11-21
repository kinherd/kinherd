// SPDX-License-Identifier: Apache-2.0

import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import seed from '../src/data/registry.snapshot.json';
import { normalizeRegistry } from '../src/lib/registry';
import RegistryExplorer from '../src/components/react/RegistryExplorer';
import WaitlistForm from '../src/components/react/WaitlistForm';
import Sandbox from '../src/components/react/Sandbox';
import { submitWaitlist, validate } from '../src/lib/waitlist';

const reg = normalizeRegistry(seed);

afterEach(() => {
  vi.restoreAllMocks();
  window.history.replaceState(null, '', '/');
});

describe('RegistryExplorer', () => {
  it('filters by status and device, keeps filters in the URL, and clears them', async () => {
    const user = userEvent.setup();
    render(<RegistryExplorer initial={reg} snapshotDate="2026-11-18" hub="https://hub" offline />);
    expect(screen.getByTestId('result-count')).toHaveTextContent('11 of 11 results');
    await user.selectOptions(screen.getByLabelText('Status'), 'fails');
    expect(screen.getByTestId('result-count')).toHaveTextContent('3 of 11 results');
    expect(window.location.search).toBe('?status=fails');
    await user.selectOptions(screen.getByLabelText('Device'), 'Google Pixel 7 Pro');
    expect(screen.getByText('No results match these filters.')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Clear filters' }));
    expect(screen.getByTestId('result-count')).toHaveTextContent('11 of 11 results');
  });

  it('searches notes and sorts by latency', async () => {
    const user = userEvent.setup();
    render(<RegistryExplorer initial={reg} snapshotDate="2026-11-18" hub="https://hub" offline />);
    await user.type(screen.getByLabelText('Search'), 'SELinux');
    expect(screen.getByTestId('result-count')).toHaveTextContent('1 of 11 results');
    await user.clear(screen.getByLabelText('Search'));
    await user.click(screen.getByRole('button', { name: /Latency/ }));
    const header = screen.getByRole('columnheader', { name: /Latency/ });
    expect(header).toHaveAttribute('aria-sort', 'ascending');
    const firstRow = screen.getAllByRole('row')[1]!;
    expect(within(firstRow).getByText('0.78 ms')).toBeInTheDocument();
  });

  it('shows live data when the hub answers, and says so', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      const body = url.endsWith('/models')
        ? { models: [] }
        : { results: [{ model: 'live-model', version: '1', device: { manufacturer: 'A', model: 'B' }, backend: 'cpu', status: 'works', p50ms: 1, date: '2026-11-19' }] };
      return new Response(JSON.stringify(body), { status: 200 });
    });
    render(<RegistryExplorer initial={reg} snapshotDate="2026-11-18" hub="https://hub" />);
    expect(await screen.findByText(/Live from the hub/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'live-model' })).toBeInTheDocument();
  });

  it('falls back to the snapshot when the hub is unreachable', async () => {
    vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('Failed to fetch'));
    render(<RegistryExplorer initial={reg} snapshotDate="2026-11-18" hub="https://hub" />);
    expect(await screen.findByText(/not reachable right now/)).toBeInTheDocument();
    expect(screen.getByTestId('result-count')).toHaveTextContent('11 of 11 results');
  });
});

describe('waitlist', () => {
  const base = { email: 'a@b.co', name: '', company: '', useCase: '', consent: true, website: '' };

  it('validates email and consent', () => {
    expect(validate(base)).toEqual({});
    expect(validate({ ...base, email: 'nope' }).email).toMatch(/valid email/);
    expect(validate({ ...base, consent: false }).consent).toBeDefined();
    expect(validate({ ...base, useCase: 'x'.repeat(1001) }).useCase).toBeDefined();
  });

  it('posts the documented JSON body including the honeypot', async () => {
    const f = vi.fn(async () => new Response(JSON.stringify({ ok: true, message: 'Thanks, you are on the list.' }), { status: 202 }));
    const r = await submitWaitlist('https://hub', { ...base, name: ' Ann ' }, f as unknown as typeof fetch);
    expect(r).toEqual({ ok: true, message: 'Thanks, you are on the list.' });
    const [url, init] = f.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('https://hub/public/v1/waitlist');
    expect(init.method).toBe('POST');
    expect(JSON.parse(String(init.body))).toEqual({ email: 'a@b.co', name: 'Ann', company: '', useCase: '', consent: true, website: '' });
  });

  it('maps hub errors and network failures to friendly messages', async () => {
    const r429 = await submitWaitlist('https://h', base, (async () => new Response('{}', { status: 429 })) as unknown as typeof fetch);
    expect(r429).toMatchObject({ ok: false, kind: 'rate' });
    const r400 = await submitWaitlist(
      'https://h',
      base,
      (async () => new Response(JSON.stringify({ error: { code: 'bad_request', message: 'email: a valid address is required' } }), { status: 400 })) as unknown as typeof fetch,
    );
    expect(r400).toMatchObject({ ok: false, kind: 'invalid', message: 'email: a valid address is required' });
    const net = await submitWaitlist('https://h', base, (async () => {
      throw new TypeError('Failed to fetch');
    }) as unknown as typeof fetch);
    expect(net).toMatchObject({ ok: false, kind: 'network' });
  });

  it('form: shows field errors, then success', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(JSON.stringify({ ok: true, message: 'Thanks, you are on the list.' }), { status: 202 }));
    render(<WaitlistForm hub="https://hub" />);
    await user.click(screen.getByRole('button', { name: 'Join the waitlist' }));
    expect(screen.getByText('Enter your email address.')).toBeInTheDocument();
    expect(screen.getByLabelText(/Work or personal email/)).toHaveFocus();
    await user.type(screen.getByLabelText(/Work or personal email/), 'me@example.com');
    await user.click(screen.getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: 'Join the waitlist' }));
    expect(await screen.findByTestId('waitlist-success')).toHaveTextContent('You’re on the list.');
  });

  it('form: graceful error when the hub is unreachable', async () => {
    const user = userEvent.setup();
    vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('Failed to fetch'));
    render(<WaitlistForm hub="https://hub" />);
    await user.type(screen.getByLabelText(/Work or personal email/), 'me@example.com');
    await user.click(screen.getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: 'Join the waitlist' }));
    expect(await screen.findByTestId('waitlist-error')).toHaveTextContent(/could not reach the server/);
  });
});

describe('Sandbox', () => {
  it('runs the simulated path and explains the routing decision', async () => {
    // reduced motion shortens every animation step
    vi.spyOn(window, 'matchMedia').mockImplementation(
      (q: string) => ({ matches: q.includes('reduce'), media: q, addEventListener() {}, removeEventListener() {} }) as unknown as MediaQueryList,
    );
    const user = userEvent.setup();
    render(<Sandbox registry={reg} samples={[{ src: '/samples/dog.jpg', alt: 'dog' }]} skipModel />);
    expect(screen.getByTestId('sandbox-explanation')).toHaveTextContent(/^Preview: Living Room TV · NPU chosen/);
    expect(screen.getByText(/Your photo never leaves this browser/)).toBeInTheDocument();
    await user.click(screen.getByTestId('sandbox-send'));
    await waitFor(() => expect(screen.getByTestId('simulated-result')).toBeInTheDocument(), { timeout: 4000 });
    expect(screen.getByTestId('sandbox-explanation')).toHaveTextContent('efficientnet-lite4-int8 works with tweaks on nnapi:mtk-mdla_shim, 22 ms');
    expect(screen.getByTestId('simulated-result')).toHaveTextContent('"servedBy": "living-room-tv"');
  });

  it('fails over when a node is taken offline', async () => {
    const user = userEvent.setup();
    render(<Sandbox registry={reg} samples={[{ src: '/samples/dog.jpg', alt: 'dog' }]} skipModel />);
    await user.click(screen.getByRole('button', { name: /Living Room TV · NPU .*take offline/ }));
    expect(screen.getByTestId('sandbox-explanation')).toHaveTextContent(/No online node can run efficientnet-lite4-int8/);
  });
});
