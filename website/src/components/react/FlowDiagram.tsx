// SPDX-License-Identifier: Apache-2.0

import { useEffect, useRef, useState } from 'react';
import { formatMs } from '../../lib/registry';
import type { SimNode } from '../../lib/sandbox/routing';

export type Phase = 'idle' | 'toHub' | 'routing' | 'toNode' | 'running' | 'back' | 'done';

interface Props {
  nodes: SimNode[];
  modelId: string;
  phase: Phase;
  chosenId: string | null;
  photo: { src: string; alt: string };
  onToggleNode: (id: string) => void;
  disabled: boolean;
}

interface Pt {
  x: number;
  y: number;
}
interface Box extends Pt {
  w: number;
  h: number;
}

/** Geometry for the two layouts. Pure, so it can be unit-tested. */
export function layout(vertical: boolean, count: number) {
  if (vertical) {
    const W = 360;
    const client: Box = { x: 90, y: 8, w: 180, h: 92 };
    const hub: Box = { x: 70, y: 150, w: 220, h: 88 };
    const cols = 2;
    const nw = 164;
    const nh = 72;
    const nodes: Box[] = Array.from({ length: count }, (_, i) => ({
      x: 12 + (i % cols) * (nw + 8),
      y: 300 + Math.floor(i / cols) * (nh + 14),
      w: nw,
      h: nh,
    }));
    const H = 300 + Math.ceil(count / cols) * (nh + 14) + 4;
    return { W, H, client, hub, nodes, vertical };
  }
  const W = 680;
  const nh = 66;
  const gap = 12;
  const H = Math.max(300, count * (nh + gap) + 40);
  const client: Box = { x: 8, y: H / 2 - 62, w: 150, h: 124 };
  const hub: Box = { x: 248, y: H / 2 - 56, w: 180, h: 112 };
  const top = (H - (count * nh + (count - 1) * gap)) / 2;
  const nodes: Box[] = Array.from({ length: count }, (_, i) => ({ x: 500, y: top + i * (nh + gap), w: 172, h: nh }));
  return { W, H, client, hub, nodes, vertical };
}

const mid = (b: Box): Pt => ({ x: b.x + b.w / 2, y: b.y + b.h / 2 });

function edges(L: ReturnType<typeof layout>) {
  const c = mid(L.client);
  const h = mid(L.hub);
  const clientToHub: [Pt, Pt] = L.vertical
    ? [{ x: c.x, y: L.client.y + L.client.h }, { x: h.x, y: L.hub.y }]
    : [{ x: L.client.x + L.client.w, y: c.y }, { x: L.hub.x, y: h.y }];
  const hubToNode = L.nodes.map((n): [Pt, Pt] =>
    L.vertical
      ? [{ x: h.x, y: L.hub.y + L.hub.h }, { x: n.x + n.w / 2, y: n.y }]
      : [{ x: L.hub.x + L.hub.w, y: h.y }, { x: n.x, y: n.y + n.h / 2 }],
  );
  return { clientToHub, hubToNode };
}

const lerp = (a: Pt, b: Pt, t: number): Pt => ({ x: a.x + (b.x - a.x) * t, y: a.y + (b.y - a.y) * t });

function useVertical(): boolean {
  const [v, setV] = useState(false);
  useEffect(() => {
    const mq = window.matchMedia('(max-width: 639px)');
    const on = () => setV(mq.matches);
    on();
    mq.addEventListener('change', on);
    return () => mq.removeEventListener('change', on);
  }, []);
  return v;
}

/** 0→1 progress of the current phase, driven by requestAnimationFrame (static under reduced motion). */
function useProgress(phase: Phase, durationMs: number): number {
  const [t, setT] = useState(0);
  const raf = useRef(0);
  useEffect(() => {
    if (window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
      setT(1);
      return;
    }
    const start = performance.now();
    const tick = (now: number) => {
      const p = Math.min(1, (now - start) / durationMs);
      setT(p);
      if (p < 1) raf.current = requestAnimationFrame(tick);
    };
    setT(0);
    raf.current = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf.current);
  }, [phase, durationMs]);
  return t;
}

export default function FlowDiagram({ nodes, modelId, phase, chosenId, photo, onToggleNode, disabled }: Props) {
  const vertical = useVertical();
  const L = layout(vertical, nodes.length);
  const E = edges(L);
  const t = useProgress(phase, 600);
  const chosenIdx = nodes.findIndex((n) => n.id === chosenId);
  const ease = (x: number) => 1 - Math.pow(1 - x, 3);

  let packet: Pt | null = null;
  if (phase === 'toHub') packet = lerp(E.clientToHub[0], E.clientToHub[1], ease(t));
  else if (phase === 'routing') packet = mid(L.hub);
  else if (phase === 'toNode' && chosenIdx >= 0) packet = lerp(E.hubToNode[chosenIdx]![0], E.hubToNode[chosenIdx]![1], ease(t));
  else if (phase === 'running' && chosenIdx >= 0) packet = mid(L.nodes[chosenIdx]!);
  else if (phase === 'back' && chosenIdx >= 0) {
    // node → hub → client in one sweep
    const [h, n] = E.hubToNode[chosenIdx]!;
    packet = t < 0.5 ? lerp(n, h, ease(t * 2)) : lerp(E.clientToHub[1], E.clientToHub[0], ease((t - 0.5) * 2));
  }

  const active = (seg: 'c' | number) => {
    if (seg === 'c') return phase === 'toHub' || phase === 'back';
    return seg === chosenIdx && (phase === 'toNode' || phase === 'running' || phase === 'back');
  };

  return (
    <svg
      viewBox={`0 0 ${L.W} ${L.H}`}
      className="sandbox-flow w-full"
      role="group"
      aria-label="Request flow from this browser to the hub and the chosen node"
    >
      <defs>
        <clipPath id="photo-clip">
          <rect x={L.client.x + 10} y={L.client.y + 30} width={L.client.w - 20} height={L.client.h - 40} rx="6" />
        </clipPath>
      </defs>

      {/* Edges */}
      <line
        x1={E.clientToHub[0].x}
        y1={E.clientToHub[0].y}
        x2={E.clientToHub[1].x}
        y2={E.clientToHub[1].y}
        className={active('c') ? 'sf-edge sf-edge-on' : 'sf-edge'}
      />
      {E.hubToNode.map(([a, b], i) => (
        <line
          key={nodes[i]!.id}
          x1={a.x}
          y1={a.y}
          x2={b.x}
          y2={b.y}
          className={active(i) ? 'sf-edge sf-edge-on' : nodes[i]!.online ? 'sf-edge' : 'sf-edge sf-edge-off'}
        />
      ))}

      {/* Client */}
      <g>
        <rect x={L.client.x} y={L.client.y} width={L.client.w} height={L.client.h} rx="12" className="sf-box" />
        <text x={L.client.x + 12} y={L.client.y + 20} className="sf-t">
          This browser
        </text>
        <image
          href={photo.src}
          x={L.client.x + 10}
          y={L.client.y + 30}
          width={L.client.w - 20}
          height={L.client.h - 40}
          preserveAspectRatio="xMidYMid slice"
          clipPath="url(#photo-clip)"
        />
      </g>

      {/* Hub */}
      <g>
        <rect
          x={L.hub.x}
          y={L.hub.y}
          width={L.hub.w}
          height={L.hub.h}
          rx="14"
          className={phase === 'routing' ? 'sf-hub sf-hub-on' : 'sf-hub'}
        />
        <text x={mid(L.hub).x} y={L.hub.y + 30} textAnchor="middle" className="sf-hub-t">
          Hub
        </text>
        <text x={mid(L.hub).x} y={L.hub.y + 52} textAnchor="middle" className="sf-s">
          key · quota · audit ✓
        </text>
        <text x={mid(L.hub).x} y={L.hub.y + 72} textAnchor="middle" className="sf-s">
          {phase === 'routing' ? 'choosing a node…' : 'router'}
        </text>
      </g>

      {/* Nodes: each one is a toggle (online / offline) */}
      {nodes.map((n, i) => {
        const b = L.nodes[i]!;
        const m = n.models[modelId];
        const chosen = n.id === chosenId && phase !== 'idle';
        const sub = !n.online
          ? 'offline'
          : !m
            ? 'no such model'
            : m.status === 'fails'
              ? 'fails here'
              : m.p50ms == null
                ? 'not measured yet'
                : `${formatMs(m.p50ms)}${m.status === 'tweaks' ? ' · tweaks' : ''}`;
        return (
          <g
            key={n.id}
            role="button"
            tabIndex={disabled ? -1 : 0}
            aria-pressed={!n.online}
            aria-label={`${n.label} ${sub} (${n.online ? 'take offline' : 'bring online'})`}
            onClick={() => onToggleNode(n.id)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault();
                onToggleNode(n.id);
              }
            }}
            className="sf-node"
          >
            <rect
              x={b.x}
              y={b.y}
              width={b.w}
              height={b.h}
              rx="12"
              className={[
                'sf-box',
                chosen ? 'sf-chosen' : '',
                !n.online ? 'sf-off' : '',
                n.kind === 'browser' ? 'sf-browser' : '',
                chosen && phase === 'running' ? 'sf-running' : '',
              ].join(' ')}
            />
            <text x={b.x + 12} y={b.y + 26} className={vertical ? 'sf-t sf-t-sm' : 'sf-t'}>
              {n.label}
            </text>
            <text x={b.x + 12} y={b.y + 48} className={!n.online || !m || m.status === 'fails' ? 'sf-s sf-s-dim' : 'sf-s'}>
              {sub}
            </text>
            <circle cx={b.x + b.w - 14} cy={b.y + b.h - 16} r="4" className={n.online ? 'sf-dot-on' : 'sf-dot-off'} />
          </g>
        );
      })}

      {packet && <circle cx={packet.x} cy={packet.y} r="7" className="sf-packet" />}
    </svg>
  );
}
