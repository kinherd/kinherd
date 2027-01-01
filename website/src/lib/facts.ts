// SPDX-License-Identifier: Apache-2.0

/**
 * Facts that more than one page states, each in one place. tests/claims.test.ts checks them against the code they
 * describe.
 */
import { site } from '../site.config';

/** What a node opens on the network (app GatewayConfig.java, node-linux/internal/llm/server.go). */
export const network = {
  directPort: 9443,
  outbound: 'Nodes connect out to the hub, so you open nothing on your router.',
  android:
    'On your home network a phone or TV also takes requests straight from your apps, on port 9443. Running a model there needs a short-lived ticket from your hub, and only private addresses are answered. "direct": false turns it off.',
  computer: 'A Linux or Mac node opens no network port.',
};

/** When a device works for the hub, by default (app OwnerProtections.java, node-linux/internal/guest/guest.go). */
export const pauses = {
  phone: 'By default a phone works for the hub only while it is charging, its screen has been off for 5 minutes, and it is not warm or on mobile data.',
  linux: 'A Linux computer works only while it is plugged in and has been unused for 10 minutes.',
  mac: 'On a Mac the node cannot tell whether somebody is using the computer: 10 minutes after the node starts, it works whenever the Mac is plugged in.',
  tv: 'A TV or box also works while somebody is watching; it pauses when it gets too hot or is on mobile data.',
};

/** Where the Android app comes from today. */
export const androidApp =
  'The Android app is not in the public releases or the Play Store. Build it from source, or install it from a hub that already has it. It needs Android 11 or newer.';

/** What we promise about the open-source project. README.md carries the same lines. */
export const promise = [
  'Kinherd is free. The code is under the Apache License 2.0, and what has been released stays that way.',
  'There are no paid features and no licence key, and nothing that is free becomes paid.',
  'Kinherd works without Kinherd Cloud. No part of the hub, the nodes or the apps needs it.',
  'Kinherd Cloud runs the same public hub code, unmodified. What it needs in the hub is built here first, for everybody.',
  'The code has no analytics, and nothing in it reports your usage to the project.',
  'You can download your account’s data at any time, free, and import it into your own hub.',
];

/** A document in the repository. */
export const repoDoc = (file: string) => `${site.repoUrl}/blob/main/${file}`;

/** What is in the free software, for the table on the product page. `doc` is a site path or a file in the repository. */
export const included: { name: string; text: string; doc: string }[] = [
  { name: 'APIs', text: 'OpenAI-compatible models, embeddings, chat and Responses; Anthropic Messages; a native API for raw images.', doc: '/docs/api/openai/' },
  { name: 'Chat with images', text: 'A vision model on a computer takes pictures in the chat request.', doc: '/docs/reference/chat-models/' },
  { name: 'Local-only keys', text: 'Every answer says whether it stayed on your network. A key marked local is refused anything else.', doc: 'docs/SERVER.md' },
  { name: 'Direct connections', text: 'At home, an app that uses our Android library sends a picture straight to the phone or TV that runs the model.', doc: 'docs/DIRECT.md' },
  { name: 'End-to-end sealing', text: 'A program can encrypt a request for the device that runs it, so the hub passes it on without reading it.', doc: 'docs/E2E.md' },
  { name: 'Accounts', text: 'Sign-in with passkeys, invitations, own keys and devices for each person, download and import of an account.', doc: 'docs/ACCOUNTS.md' },
  { name: 'Groups', text: 'Share devices with people you know on the same hub.', doc: 'docs/GROUPS.md' },
  { name: 'Home Assistant and MQTT', text: 'A bridge that runs a model on an MQTT message or a Frigate event and sends the result back.', doc: 'docs/HOME-ASSISTANT.md' },
  { name: 'Limits and teams', text: 'Requests per minute and per day, tokens per minute, and teams of keys that share limits.', doc: 'docs/SERVER.md' },
  { name: 'Monitoring', text: 'Dashboard, request log, usage, Prometheus metrics and signed webhooks.', doc: 'docs/SERVER.md' },
  { name: 'Device check', text: 'A command that says what a computer has, and an estimate of which models fit it.', doc: 'docs/DEVICE_PROBE.md' },
  { name: 'Signed models and updates', text: 'Models from the hub and updates are installed only with a signature you trust. A bad model can be withdrawn from every node.', doc: '/docs/reference/revocation/' },
  { name: 'Client code', text: 'An Android library, and small helpers for JavaScript and Python.', doc: '/docs/reference/client-library/' },
];
