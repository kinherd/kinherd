// SPDX-License-Identifier: Apache-2.0

/** Waitlist form logic: validation and the POST to the hub's public endpoint. Pure apart from fetch. */
export interface WaitlistInput {
  email: string;
  name: string;
  company: string;
  useCase: string;
  consent: boolean;
  /** Honeypot: must stay empty. */
  website: string;
}

export type FieldErrors = Partial<Record<'email' | 'name' | 'company' | 'useCase' | 'consent', string>>;

const EMAIL = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;

export function validate(v: WaitlistInput): FieldErrors {
  const e: FieldErrors = {};
  const email = v.email.trim();
  if (!email) e.email = 'Enter your email address.';
  else if (!EMAIL.test(email) || email.length > 254) e.email = 'Enter a valid email address, like name@example.com.';
  if (v.name.length > 100) e.name = 'At most 100 characters.';
  if (v.company.length > 100) e.company = 'At most 100 characters.';
  if (v.useCase.length > 1000) e.useCase = 'At most 1000 characters.';
  if (!v.consent) e.consent = 'Please agree so we can store your details and email you about the beta.';
  return e;
}

export type SubmitResult = { ok: true; message: string } | { ok: false; kind: 'invalid' | 'rate' | 'closed' | 'network' | 'server'; message: string };

export async function submitWaitlist(hub: string, v: WaitlistInput, fetchImpl: typeof fetch = fetch, timeoutMs = 10000): Promise<SubmitResult> {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const res = await fetchImpl(`${hub}/public/v1/waitlist`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
      credentials: 'omit',
      signal: ctrl.signal,
      body: JSON.stringify({
        email: v.email.trim(),
        name: v.name.trim(),
        company: v.company.trim(),
        useCase: v.useCase.trim(),
        consent: v.consent,
        website: v.website,
      }),
    });
    let body: { message?: string; error?: { message?: string } } = {};
    try {
      body = await res.json();
    } catch {
      /* not JSON */
    }
    if (res.ok) return { ok: true, message: body.message || 'Thanks, you are on the list.' };
    const msg = body.error?.message;
    if (res.status === 400) return { ok: false, kind: 'invalid', message: msg || 'Please check the form and try again.' };
    if (res.status === 429) return { ok: false, kind: 'rate', message: 'Too many sign-ups from your network right now. Please try again in an hour.' };
    if (res.status === 403) return { ok: false, kind: 'closed', message: 'Sign-ups from this website are not enabled on the server yet.' };
    if (res.status === 404) return { ok: false, kind: 'closed', message: 'The waitlist is closed at the moment.' };
    return { ok: false, kind: 'server', message: 'Something went wrong on our side. Your details were not saved; please try again later.' };
  } catch {
    return { ok: false, kind: 'network', message: 'We could not reach the server, so your details were not sent. Please try again later.' };
  } finally {
    clearTimeout(timer);
  }
}
