// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react';
import type { Registry } from '../../lib/registry';
import { formatMs } from '../../lib/registry';
import {
  BROWSER_MODEL,
  DEMO_MODELS,
  browserNode,
  route,
  simulatedNodes,
  type Decision,
  type SimNode,
} from '../../lib/sandbox/routing';
import type { Classification, LoadProgress } from '../../lib/sandbox/classifier';
import FlowDiagram, { type Phase } from './FlowDiagram';

export interface SandboxProps {
  registry: Registry;
  samples: { src: string; alt: string }[];
  /** Hide "Join as a node" (CI without the model file). */
  skipModel?: boolean;
}

type JoinState =
  | { kind: 'idle' }
  | { kind: 'loading'; progress: LoadProgress }
  | { kind: 'joined'; backend: string; p50ms: number }
  | { kind: 'error'; message: string };

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));

function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined' && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

/** Visual duration of the "running" step: the real latency, clamped so 0.8 ms is still visible and 1.6 s is not slow. */
export function visualRunMs(ms: number | null | undefined): number {
  return Math.max(450, Math.min(1600, ms ?? 600));
}

export default function Sandbox({ registry, samples, skipModel = false }: SandboxProps) {
  const [ready, setReady] = useState(false);
  const [nodes, setNodes] = useState<SimNode[]>(() => simulatedNodes(registry));
  const [modelId, setModelId] = useState<string>(DEMO_MODELS[0]!.id);
  const [photo, setPhoto] = useState<{ src: string; alt: string; own: boolean }>(() => ({ ...samples[0]!, own: false }));
  const [phase, setPhase] = useState<Phase>('idle');
  const [decision, setDecision] = useState<Decision | null>(null);
  const [result, setResult] = useState<{ decision: Decision; real: Classification | null } | null>(null);
  const [join, setJoin] = useState<JoinState>({ kind: 'idle' });
  const [dragOver, setDragOver] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const imgRef = useRef<HTMLImageElement>(null);
  const objectUrl = useRef<string | null>(null);
  const running = phase !== 'idle' && phase !== 'done';
  const fileId = useId();
  const modelSelId = useId();

  useEffect(() => {
    setReady(true);
    return () => {
      if (objectUrl.current) URL.revokeObjectURL(objectUrl.current);
    };
  }, []);

  const preview = useMemo(() => route(nodes, modelId), [nodes, modelId]);
  const joined = join.kind === 'joined';

  const takeFile = useCallback((file: File | undefined) => {
    setError(null);
    if (!file) return;
    if (!file.type.startsWith('image/')) {
      setError('That file is not an image. Try a JPEG, PNG or WebP photo.');
      return;
    }
    if (objectUrl.current) URL.revokeObjectURL(objectUrl.current);
    // A blob: URL points at memory inside this tab. The file is never read by anything but this page.
    objectUrl.current = URL.createObjectURL(file);
    setPhoto({ src: objectUrl.current, alt: `Your photo: ${file.name}`, own: true });
    setResult(null);
    setPhase('idle');
  }, []);

  const toggleNode = (id: string) => {
    if (running) return;
    setNodes((ns) => ns.map((n) => (n.id === id ? { ...n, online: !n.online } : n)));
    // The previous answer no longer applies: show the new routing preview.
    setPhase('idle');
    setDecision(null);
    setResult(null);
  };

  const send = async () => {
    if (running) return;
    setError(null);
    setResult(null);
    const d = route(nodes, modelId);
    setDecision(null);
    const quick = prefersReducedMotion();
    const step = (ms: number) => wait(quick ? Math.min(ms, 120) : ms);
    setPhase('toHub');
    await step(650);
    setPhase('routing');
    setDecision(d);
    await step(700);
    if (!d.chosen) {
      setPhase('done');
      setResult({ decision: d, real: null });
      return;
    }
    setPhase('toNode');
    await step(650);
    setPhase('running');
    let real: Classification | null = null;
    if (d.chosen.node.kind === 'browser' && imgRef.current) {
      try {
        const { classify } = await import('../../lib/sandbox/classifier');
        if (!imgRef.current.complete) await imgRef.current.decode();
        real = await classify(imgRef.current);
        await step(Math.max(0, 450 - real.totalMs));
      } catch (e) {
        setError(e instanceof Error ? e.message : String(e));
      }
    } else {
      await step(visualRunMs(d.chosen.m.requestMs ?? d.chosen.m.p50ms));
    }
    setPhase('back');
    await step(650);
    setPhase('done');
    setResult({ decision: d, real });
  };

  const joinAsNode = async () => {
    if (join.kind === 'loading' || joined) return;
    setJoin({ kind: 'loading', progress: { stage: 'download', loaded: 0, total: 1 } });
    try {
      const { loadClassifier } = await import('../../lib/sandbox/classifier');
      const { backend, p50ms } = await loadClassifier((progress) => setJoin({ kind: 'loading', progress }));
      setJoin({ kind: 'joined', backend, p50ms });
      setNodes((ns) => [...ns.filter((n) => n.kind !== 'browser'), browserNode(Math.round(p50ms * 10) / 10, backend)]);
      setModelId(BROWSER_MODEL);
      setResult(null);
      setPhase('idle');
    } catch (e) {
      setJoin({ kind: 'error', message: e instanceof Error ? e.message : String(e) });
    }
  };

  const chosenId = phase === 'idle' ? null : (decision?.chosen?.node.id ?? null);

  return (
    <div className="grid gap-6 lg:grid-cols-[22rem_1fr]">
      {/* Controls */}
      <div className="flex flex-col gap-6">
        <fieldset className="card p-5">
          <legend className="sr-only">Photo</legend>
          <h2 className="text-sm font-semibold">1. Pick or drop a photo</h2>
          <div className="mt-3 grid grid-cols-4 gap-2">
            {samples.map((s) => (
              <button
                key={s.src}
                type="button"
                aria-pressed={photo.src === s.src}
                onClick={() => {
                  setPhoto({ ...s, own: false });
                  setResult(null);
                  setPhase('idle');
                }}
                className="overflow-hidden rounded-lg border-2 border-transparent aria-pressed:border-accent"
              >
                <img src={s.src} alt={s.alt} width={80} height={60} className="aspect-[4/3] w-full object-cover" loading="lazy" />
              </button>
            ))}
          </div>
          <div
            onDragOver={(e) => {
              e.preventDefault();
              setDragOver(true);
            }}
            onDragLeave={() => setDragOver(false)}
            onDrop={(e) => {
              e.preventDefault();
              setDragOver(false);
              takeFile(e.dataTransfer.files[0]);
            }}
            className={`mt-3 rounded-lg border border-dashed p-4 text-center text-sm transition-colors has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-accent ${
              dragOver ? 'border-accent bg-accent-low' : 'border-control'
            }`}
          >
            <label htmlFor={fileId} className="cursor-pointer font-medium text-accent hover:underline">
              Choose your own photo
            </label>
            <span className="text-muted"> or drop it here</span>
            <input
              id={fileId}
              type="file"
              accept="image/*"
              className="sr-only"
              data-testid="sandbox-file"
              onChange={(e) => takeFile(e.target.files?.[0])}
            />
          </div>
          <p className="mt-3 flex gap-2 rounded-lg bg-works-bg p-3 text-xs leading-relaxed text-works">
            <span aria-hidden="true">🔒</span>
            <span>
              <strong>Your photo never leaves this browser.</strong> Nothing is uploaded, not to us and not to a hub. The simulated
              path only animates; “Join as a node” runs the model inside this tab.
            </span>
          </p>
        </fieldset>

        <div className="card p-5">
          <label htmlFor={modelSelId} className="text-sm font-semibold">
            2. Choose a model and send
          </label>
          <select
            id={modelSelId}
            value={modelId}
            onChange={(e) => {
              setModelId(e.target.value);
              setResult(null);
              setPhase('idle');
            }}
            disabled={running}
            className="mt-3 h-10 w-full rounded-lg border border-control bg-elevated px-3 text-sm"
          >
            {DEMO_MODELS.map((m) => (
              <option key={m.id} value={m.id} disabled={m.id === BROWSER_MODEL && !joined}>
                {m.label}
                {m.id === BROWSER_MODEL && !joined ? ' (join as a node first)' : ''}
              </option>
            ))}
          </select>
          <button
            type="button"
            onClick={send}
            disabled={running || !ready}
            data-testid="sandbox-send"
            className={`mt-3 inline-flex h-11 w-full items-center justify-center rounded-md bg-accent px-5 text-sm font-semibold text-on-accent transition-opacity hover:bg-accent-high ${DIMMED}`}
          >
            {running ? 'Routing…' : <ButtonText ready={ready}>Send through the hub</ButtonText>}
          </button>
          <p className="mt-3 text-xs text-muted">
            Tip: click a node in the diagram to take it offline and watch the hub fail over.
          </p>
        </div>

        {!skipModel && (
          <div className="card border-accent p-5" data-testid="join-card">
            <h2 className="text-sm font-semibold">3. Join as a node</h2>
            <p className="mt-2 text-sm leading-relaxed text-muted">
              Your browser becomes a real node: it downloads 6 to 7.5 MB from this site (a 3.5 MB MobileNetV2, int8,
              Apache-2.0, and the ONNX Runtime WebAssembly, 2.5 to 4 MB depending on the compression), checks the model’s SHA-256, benchmarks itself and joins the list.
            </p>
            <JoinPanel state={join} ready={ready} onJoin={joinAsNode} />
          </div>
        )}
      </div>

      {/* Flow + results */}
      <div className="flex min-w-0 flex-col gap-6">
        <div className="card p-3 sm:p-5">
          <FlowDiagram
            nodes={nodes}
            modelId={modelId}
            phase={phase}
            chosenId={chosenId}
            photo={photo}
            onToggleNode={toggleNode}
            disabled={running}
          />
          <p className="sr-only" aria-live="polite" data-testid="sandbox-phase">
            {phaseText(phase, decision)}
          </p>
          {/* Hidden full-resolution copy for the classifier. */}
          <img ref={imgRef} src={photo.src} alt="" className="hidden" aria-hidden="true" />
        </div>

        <div className="card p-5" aria-live="polite">
          <h2 className="text-sm font-semibold">Routing decision</h2>
          <p className="mt-2 text-sm leading-relaxed" data-testid="sandbox-explanation">
            {phase === 'idle' ? `Preview: ${preview.explanation}` : decision ? decision.explanation : 'The hub checks the key, quota and audit log…'}
          </p>
          <ul className="mt-4 space-y-2 text-sm">
            {(phase === 'idle' ? preview : (decision ?? preview)).ranked.map((c, i) => (
              <li key={c.node.id} className="flex flex-wrap items-baseline justify-between gap-2">
                <span>
                  <span className="font-mono text-xs text-muted">#{i + 1}</span> {c.node.label}{' '}
                  <span className="text-muted">· {c.m.backend}</span>
                </span>
                <span className="font-mono">{formatMs(c.m.p50ms)}</span>
              </li>
            ))}
            {(phase === 'idle' ? preview : (decision ?? preview)).rejected.map((r) => (
              <li key={r.node.id} className="text-muted">
                <span className="line-through decoration-1">{r.node.label}</span>: {r.reason}
              </li>
            ))}
          </ul>
        </div>

        {error && (
          <p role="alert" className="rounded-lg bg-fails-bg p-4 text-sm text-fails">
            {error}
          </p>
        )}

        {result && <ResultPanel result={result} />}
      </div>
    </div>
  );
}

function phaseText(p: Phase, d: Decision | null): string {
  switch (p) {
    case 'toHub':
      return 'Request travelling to the hub.';
    case 'routing':
      return 'Hub checks the key and chooses a node.';
    case 'toNode':
      return `Hub forwards the job to ${d?.chosen?.node.label ?? 'a node'}.`;
    case 'running':
      return `${d?.chosen?.node.label ?? 'The node'} is running the model.`;
    case 'back':
      return 'Result travelling back.';
    case 'done':
      return 'Done.';
    default:
      return '';
  }
}

const DIMMED = 'disabled:opacity-60 noscript:disabled:opacity-100';

/** The built page has the buttons before their script: until it runs they say so, and without JavaScript they look as usual. */
function ButtonText({ ready, children }: { ready: boolean; children: string }) {
  if (ready) return children;
  return (
    <>
      <span className="needs-js">Loading the demo…</span>
      <span className="js-off">{children}</span>
    </>
  );
}

function JoinPanel({ state, ready, onJoin }: { state: JoinState; ready: boolean; onJoin: () => void }) {
  if (state.kind === 'joined') {
    return (
      <p className="mt-4 rounded-lg bg-works-bg p-3 text-sm text-works" data-testid="join-status">
        <strong>Connected.</strong> This browser is a node: {state.backend}, p50 {formatMs(state.p50ms)} per image on your own
        hardware. Pick “runs in your browser” and send.
      </p>
    );
  }
  if (state.kind === 'loading') {
    const p = state.progress;
    const pct = p.stage === 'download' ? Math.floor((p.loaded / p.total) * 100) : 100;
    return (
      <div className="mt-4">
        <p className="text-sm text-muted">
          <span role="status">{p.stage === 'download' ? 'Downloading the runtime and the model…' : 'Starting and benchmarking the model…'}</span>
          {p.stage === 'download' && ` ${pct} %`}
        </p>
        <div className="mt-2 h-1.5 overflow-hidden rounded-full bg-subtle">
          <div
            className="h-full rounded-full bg-accent transition-[width]"
            style={{ width: `${pct}%` }}
          />
        </div>
      </div>
    );
  }
  return (
    <>
      {state.kind === 'error' && (
        <p role="alert" className="mt-3 text-sm text-fails">
          Could not start the in-browser node: {state.message}
        </p>
      )}
      <button
        type="button"
        onClick={onJoin}
        disabled={!ready}
        data-testid="join-node"
        className={`mt-4 inline-flex h-11 w-full items-center justify-center rounded-md border border-control bg-elevated px-5 text-sm font-semibold hover:bg-subtle ${DIMMED}`}
      >
        {state.kind === 'error' ? 'Try again' : <ButtonText ready={ready}>Join as a node</ButtonText>}
      </button>
    </>
  );
}

function ResultPanel({ result }: { result: { decision: Decision; real: Classification | null } }) {
  const { decision, real } = result;
  const c = decision.chosen;
  if (!c) {
    return (
      <div className="card p-5">
        <h2 className="text-sm font-semibold">Response</h2>
        <pre className="mt-3 overflow-x-auto rounded-lg bg-subtle p-3 font-mono text-xs">
          {`503 {"error":{"code":"unavailable","message":"no online node offers ${decision.modelId}"}}`}
        </pre>
        <p className="mt-3 text-sm text-muted">The Android client library would now use the app’s own fallback model.</p>
      </div>
    );
  }
  if (c.node.kind === 'browser' && real) {
    return (
      <div className="card p-5" data-testid="browser-result">
        <div className="flex flex-wrap items-baseline justify-between gap-2">
          <h2 className="text-sm font-semibold">Real result from your browser</h2>
          <p className="font-mono text-xs text-muted">
            inference {formatMs(real.inferMs)} · pre-processing {formatMs(real.prepMs)} · total {formatMs(real.totalMs)}
          </p>
        </div>
        <ol className="mt-4 space-y-3" data-testid="browser-labels">
          {real.labels.map((l) => (
            <li key={l.index}>
              <div className="flex justify-between gap-3 text-sm">
                <span className="font-medium">{l.label}</span>
                <span className="font-mono text-muted">{(l.score * 100).toFixed(1)} %</span>
              </div>
              <div className="mt-1 h-1.5 overflow-hidden rounded-full bg-subtle">
                <div className="h-full rounded-full bg-accent" style={{ width: `${Math.max(1, l.score * 100)}%` }} />
              </div>
            </li>
          ))}
        </ol>
        <p className="mt-4 text-xs text-muted">
          MobileNetV2 int8 (ONNX Model Zoo, Apache-2.0) on ONNX Runtime Web. Computed in this tab; nothing was uploaded.
        </p>
      </div>
    );
  }
  const body = {
    model: { id: decision.modelId, version: '1' },
    output: '…',
    ms: c.m.requestMs ?? c.m.p50ms,
    backend: c.m.backend,
    servedBy: c.node.name,
    via: 'hub',
  };
  return (
    <div className="card p-5" data-testid="simulated-result">
      <h2 className="text-sm font-semibold">Simulated response</h2>
      <pre className="mt-3 overflow-x-auto rounded-lg bg-subtle p-3 font-mono text-xs leading-relaxed">{JSON.stringify(body, null, 2)}</pre>
      <p className="mt-3 text-sm text-muted">
        Timings are the registry’s measured numbers for {c.node.device}. No labels are shown because nothing ran: join as a node
        to see a real result computed in your browser.
      </p>
      {c.m.tweaks && (
        <p className="mt-3 text-sm">
          <span className="font-semibold text-tweaks">Tweak this node needed: </span>
          {c.m.tweaks}
        </p>
      )}
    </div>
  );
}
