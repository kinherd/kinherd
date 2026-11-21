// SPDX-License-Identifier: Apache-2.0

import { useEffect, useId, useRef, useState } from 'react';
import { submitWaitlist, validate, type FieldErrors, type WaitlistInput } from '../../lib/waitlist';

interface Props {
  /** Base URL of the hub's /public/v1 API: '' when the hub serves this site (same-origin). */
  hub: string;
}

const INTEREST: Record<string, string> = {
  enterprise: 'Company use: ',
  oem: 'Device maker: ',
  pro: 'Remote access / several hubs: ',
};

export default function WaitlistForm({ hub }: Props) {
  const [v, setV] = useState<WaitlistInput>({ email: '', name: '', company: '', useCase: '', consent: false, website: '' });
  const [errors, setErrors] = useState<FieldErrors>({});
  const [state, setState] = useState<{ kind: 'idle' | 'sending' } | { kind: 'done'; message: string } | { kind: 'error'; message: string }>({
    kind: 'idle',
  });
  const ids = { email: useId(), name: useId(), company: useId(), useCase: useId(), consent: useId(), website: useId() };
  const statusRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const i = new URLSearchParams(window.location.search).get('interest');
    if (i && INTEREST[i]) setV((x) => ({ ...x, useCase: x.useCase || INTEREST[i]! }));
  }, []);

  const set = <K extends keyof WaitlistInput>(k: K, val: WaitlistInput[K]) => setV((x) => ({ ...x, [k]: val }));

  const onSubmit = async (e: { preventDefault(): void }) => {
    e.preventDefault();
    const errs = validate(v);
    setErrors(errs);
    const first = Object.keys(errs)[0] as keyof typeof ids | undefined;
    if (first) {
      document.getElementById(ids[first])?.focus();
      return;
    }
    setState({ kind: 'sending' });
    const r = await submitWaitlist(hub, v);
    setState(r.ok ? { kind: 'done', message: r.message } : { kind: 'error', message: r.message });
    requestAnimationFrame(() => statusRef.current?.focus());
  };

  if (state.kind === 'done') {
    return (
      <div ref={statusRef} tabIndex={-1} role="status" className="card p-8 text-center" data-testid="waitlist-success">
        <p className="text-2xl font-semibold">You’re on the list.</p>
        <p className="mt-3 text-muted">{state.message} We will email you when the private beta opens. No newsletters in between.</p>
      </div>
    );
  }

  const field = 'mt-1.5 w-full rounded-lg border border-line-strong bg-elevated px-3 py-2.5 text-sm text-fg placeholder:text-muted aria-invalid:border-fails';
  const err = (k: keyof FieldErrors) =>
    errors[k] ? (
      <p id={`${ids[k]}-err`} className="mt-1.5 text-sm text-fails">
        {errors[k]}
      </p>
    ) : null;

  return (
    <form
      noValidate
      onSubmit={onSubmit}
      action={`${hub}/public/v1/waitlist`}
      method="post"
      className="card space-y-5 p-6 sm:p-8"
      aria-describedby="waitlist-privacy"
    >
      <div>
        <label htmlFor={ids.email} className="text-sm font-medium">
          Work or personal email <span className="text-fails">*</span>
        </label>
        <input
          id={ids.email}
          name="email"
          type="email"
          autoComplete="email"
          required
          value={v.email}
          onChange={(e) => set('email', e.target.value)}
          aria-invalid={!!errors.email}
          aria-describedby={errors.email ? `${ids.email}-err` : undefined}
          className={field}
          placeholder="name@example.com"
        />
        {err('email')}
      </div>
      <div className="grid gap-5 sm:grid-cols-2">
        <div>
          <label htmlFor={ids.name} className="text-sm font-medium">
            Name
          </label>
          <input id={ids.name} name="name" autoComplete="name" value={v.name} maxLength={100} onChange={(e) => set('name', e.target.value)} aria-invalid={!!errors.name} className={field} />
          {err('name')}
        </div>
        <div>
          <label htmlFor={ids.company} className="text-sm font-medium">
            Company <span className="font-normal text-muted">(optional)</span>
          </label>
          <input id={ids.company} name="company" autoComplete="organization" value={v.company} maxLength={100} onChange={(e) => set('company', e.target.value)} aria-invalid={!!errors.company} className={field} />
          {err('company')}
        </div>
      </div>
      <div>
        <label htmlFor={ids.useCase} className="text-sm font-medium">
          What would you run on it?
        </label>
        <textarea
          id={ids.useCase}
          name="useCase"
          rows={4}
          maxLength={1000}
          value={v.useCase}
          onChange={(e) => set('useCase', e.target.value)}
          aria-invalid={!!errors.useCase}
          className={field}
          placeholder="e.g. embeddings for my photo app, a card scanner, a fleet of office screens…"
        />
        {err('useCase')}
      </div>
      {/* Honeypot: hidden from people and assistive tech; bots fill it and are silently ignored by the hub. */}
      <div className="hidden" aria-hidden="true">
        <label htmlFor={ids.website}>Website</label>
        <input id={ids.website} name="website" tabIndex={-1} autoComplete="off" value={v.website} onChange={(e) => set('website', e.target.value)} />
      </div>
      <div>
        <div className="flex gap-3">
          <input
            id={ids.consent}
            name="consent"
            type="checkbox"
            value="true"
            checked={v.consent}
            onChange={(e) => set('consent', e.target.checked)}
            aria-invalid={!!errors.consent}
            aria-describedby={errors.consent ? `${ids.consent}-err` : undefined}
            className="mt-0.5 size-5 shrink-0 accent-[var(--brand-accent)]"
          />
          <label htmlFor={ids.consent} className="text-sm leading-relaxed">
            I agree that my details are stored to contact me about the private beta, as described in the{' '}
            <a href="/legal/privacy/" className="text-accent underline">
              privacy policy
            </a>
            . I can ask for deletion at any time. <span className="text-fails">*</span>
          </label>
        </div>
        {err('consent')}
      </div>
      {state.kind === 'error' && (
        <div ref={statusRef} tabIndex={-1} role="alert" className="rounded-lg bg-fails-bg p-4 text-sm text-fails" data-testid="waitlist-error">
          {state.message}
        </div>
      )}
      <noscript>
        <p className="text-sm text-muted">
          Without JavaScript the form is sent straight to our server, which takes you to a confirmation page (or shows a
          short message; use your browser’s back button afterwards).
        </p>
      </noscript>
      <button
        type="submit"
        disabled={state.kind === 'sending'}
        className="inline-flex h-11 w-full items-center justify-center rounded-md bg-accent px-6 text-sm font-semibold text-on-accent hover:bg-accent-high disabled:opacity-60 sm:w-auto"
      >
        {state.kind === 'sending' ? 'Sending…' : 'Join the waitlist'}
      </button>
      <p id="waitlist-privacy" className="text-xs text-muted">
        Sent only to our own server. No tracking, no third parties. Fields marked * are required.
      </p>
    </form>
  );
}
