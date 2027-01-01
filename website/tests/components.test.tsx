// SPDX-License-Identifier: Apache-2.0

import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import seed from '../src/data/registry.snapshot.json';
import { normalizeRegistry } from '../src/lib/registry';
import Sandbox from '../src/components/react/Sandbox';

const reg = normalizeRegistry(seed);

afterEach(() => vi.restoreAllMocks());

describe('Sandbox', () => {
  it('runs the simulated path and explains the routing decision', async () => {
    // reduced motion shortens every animation step
    vi.spyOn(window, 'matchMedia').mockImplementation(
      (q: string) => ({ matches: q.includes('reduce'), media: q, addEventListener() {}, removeEventListener() {} }) as unknown as MediaQueryList,
    );
    const user = userEvent.setup();
    render(<Sandbox registry={reg} samples={[{ src: '/samples/dog.webp', alt: 'dog' }]} skipModel />);
    expect(screen.getByTestId('sandbox-explanation')).toHaveTextContent(/^Preview: Living Room TV · NPU chosen/);
    expect(screen.getByText(/Your photo never leaves this browser/)).toBeInTheDocument();
    await user.click(screen.getByTestId('sandbox-send'));
    await waitFor(() => expect(screen.getByTestId('simulated-result')).toBeInTheDocument(), { timeout: 4000 });
    expect(screen.getByTestId('sandbox-explanation')).toHaveTextContent('efficientnet-lite4-int8 works with tweaks on nnapi:mtk-mdla_shim, 22 ms');
    expect(screen.getByTestId('simulated-result')).toHaveTextContent('"servedBy": "living-room-tv"');
  });

  it('fails over when a node is taken offline', async () => {
    const user = userEvent.setup();
    render(<Sandbox registry={reg} samples={[{ src: '/samples/dog.webp', alt: 'dog' }]} skipModel />);
    await user.click(screen.getByRole('button', { name: /Living Room TV · NPU .*take offline/ }));
    expect(screen.getByTestId('sandbox-explanation')).toHaveTextContent(/No online node can run efficientnet-lite4-int8/);
    await user.click(screen.getByTestId('sandbox-send'));
    expect(await screen.findByText(/^404 .*"model_not_found"/, {}, { timeout: 4000 })).toBeInTheDocument();
  });
});
