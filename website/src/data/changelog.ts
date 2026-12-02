// SPDX-License-Identifier: Apache-2.0

/**
 * Public changelog: the /changelog/ page and the Atom feed at /changelog.xml are built from this list.
 *
 * Rules (tests/changelog.test.ts checks them):
 * - Newest first. `date` is the day it shipped (YYYY-MM-DD), never a future day.
 * - Only what has shipped: no plans, no "coming soon". A node release gets its entry with its tag (CI checks that
 *   every tag has one); the site is deployed with it once the signed release and update manifest are published on
 *   the hub (docs/UPDATES.md step 4).
 * - A tagged release whose signed release is not yet on the hub keeps `published: false`; the site skips it everywhere.
 *   When the release is on the hub, remove the field and deploy the site.
 * - A node release (Android app + Linux node, `node-vX.Y.Z` tag) has `tag` and the tag's date
 *   (`git for-each-ref --format='%(refname:short) %(creatordate:short)' refs/tags/node-v*`); every node tag has an entry.
 *   Releases older than this repository's first tag (up to node-v0.2.10) were tagged in the project's earlier
 *   repository; their entries keep the tag name but are not checked against this repository's tags.
 * - Hub and website milestones have no tag.
 * - Our own words, in the user's terms. No personal names, emails or internal hostnames.
 *
 * How to add an entry: website/README.md "Changelog".
 */
export type Area = 'hub' | 'node' | 'android' | 'website' | 'sdk' | 'security';

export interface ChangelogEntry {
  /** Day it shipped, YYYY-MM-DD. */
  date: string;
  title: string;
  /** Release tag for node releases (node-vX.Y.Z); absent for hub and website milestones. */
  tag?: string;
  areas: Area[];
  items: string[];
  /**
   * `false` while the entry's release is tagged but its signed release is not yet on the hub: the entry exists (the
   * tag test needs it) but is left out of /changelog/, the Atom feed and every list. Absent = published.
   */
  published?: false;
}

/** Entries the site shows: everything except tagged-but-unpublished releases. */
export const publishedEntries = (list: ChangelogEntry[]): ChangelogEntry[] => list.filter((e) => e.published !== false);

export const AREA_LABEL: Record<Area, string> = {
  hub: 'Hub',
  node: 'Linux node',
  android: 'Android app',
  website: 'Website',
  sdk: 'SDKs',
  security: 'Security',
};

export const entries: ChangelogEntry[] = [
  {
    date: '2026-12-02',
    tag: 'node-v0.3.7',
    published: false, // tagged; remove once the signed release is on the hub
    title: 'Much faster follow-up questions on phones, and faster answers with an optional drafter',
    areas: ['android', 'security', 'node'],
    items: [
      'Follow-up questions to a phone answer much sooner. A sealed hub request gets a cache ticket back; a caller that sends it with its next sealed request reuses what it already sent (for example the same facts, only the question differs), so the phone reads only the new part. In a test with the phone engine on a Mac’s CPU, the first answer token came after 0.09 instead of 1.7 seconds, with the same answer. Only that caller can use its ticket: another caller, the owner or the hub never reuses it, and a reload of the model ends every ticket.',
      'Privacy: a sealed caller’s own instructions (its system messages and tools) are never shared with later requests, and the phone’s log keeps only the answer size, speed and total time for a sealed request, not the size of its prompt or what was reused.',
      'Model packages may ship an MTP drafter for their chat model (llm.mtp): the phone then drafts a few tokens at a time and the model checks them in one step, with the same answers. In tests on a Mac’s CPU answers came about 35-40% faster. It is off unless a package names a drafter, and no published package does yet.',
      'Docs: a recipe for running the Linux node in a strictly sandboxed systemd unit (docs/NODE_SANDBOX.md), not yet tried on a machine.',
    ],
  },
  {
    date: '2026-12-01',
    tag: 'node-v0.3.6',
    title: 'Faster phone answers for hub requests, and a privacy fix in the chat cache',
    areas: ['android', 'security'],
    items: [
      'Fixed: in 0.3.5 a phone could reuse the cached start of the previous chat request for the next one, so how fast a hub request was answered could hint at how an earlier request, another person’s or the owner’s own, began. A hub request now reuses only the fixed instruction text that an earlier hub request left in the cache, never the owner’s own chats and never the question part.',
      'Phones answer hub requests sooner: the shared instruction text at the start of a request is read once and kept, and the start-up thread tuner also tries every CPU the app may use for reading the prompt. On a Pixel 7 Pro serving with the screen off, a typical question is answered in about 5.2 instead of 6.5 seconds, with the same answers.',
    ],
  },
  {
    date: '2026-11-30',
    tag: 'node-v0.3.5',
    title: 'Sealed chat, faster chat on phones, and the chat engine switch in Settings',
    areas: ['android', 'node', 'hub', 'security'],
    items: [
      'Chat models answer end-to-end sealed requests: the app opens a sealed OpenAI chat request, runs it and seals the answer, so a hosted hub relays chat it cannot read. Answers come in one piece for now; the token counts travel in the clear.',
      'Settings has a Chat engine switch: the owner turns the on-device chat engine on or off in the app instead of editing gateway.conf. A recipe still cannot turn it on.',
      'The Linux and macOS node passes chat_template_kwargs.enable_thinking to llama-server, so a client can ask for thinking per request.',
      'Chat on phones is faster: without a cpuMask the engine times a few thread and CPU choices at load, and again when Android moves the app between CPU sets, and keeps the fastest. On a Pixel 7 Pro serving with the screen off, answers come about twice as fast (4.8 to 9.6 tokens per second) and are the same.',
      'Sealed chat answers carry the real token counts.',
      'Hubs can show the operator’s home, privacy and terms links on every account page (accounts.footerLinks).',
    ],
  },
  {
    date: '2026-11-29', // the tag's date: git for-each-ref --format='%(creatordate:short)' refs/tags/node-v0.3.4
    tag: 'node-v0.3.4',
    title: 'LoRA adapters and CPU pinning for chat on the phone',
    areas: ['android'],
    items: [
      'Chat packages on the Android phone app can carry a LoRA adapter: llm.lora and llm.loraScale in the manifest. The adapter is part of the signed package and its hash is checked before every load.',
      'Chat packages can pin the engine\'s threads to chosen CPUs with llm.cpuMask, for example the big cores. Without it the system decides, as before.',
    ],
  },
  {
    date: '2026-11-28', // the tag's date: git for-each-ref --format='%(creatordate:short)' refs/tags/node-v0.3.3
    tag: 'node-v0.3.3',
    title: 'LoRA adapters and a recipe\'s own task gate',
    areas: ['node'],
    items: [
      'Chat models on the Linux and macOS node can load a LoRA adapter: lora, loraSha256 and loraScale in the model\'s config. The node pins the adapter file like the model and adds the flag itself.',
      'kinherd-node gates can run a seventh gate, task: a recipe\'s own held-out prompts, scored strictly, with a floor per suite (gates -task). Proof records list the scores and the fixture\'s SHA-256.',
      'The engine sandbox now shows the versioned links of pinned libraries, so a self-built llama.cpp with shared libraries starts in the sandbox.',
    ],
  },
  {
    date: '2026-11-27',
    tag: 'node-v0.3.2',
    title: 'Revocation lists, a sandboxed chat engine and chat on the phone',
    areas: ['node', 'android', 'security'],
    items: [
      'Hubs can publish a signed revocation list: devices take a named model or recipe out of service at once, and stop serving other owners when their list is too old.',
      'A publisher key that is no longer trusted takes effect at once: its models are unloaded and kept aside, and the hub stops offering them.',
      'On a phone paired with a hub, local access tokens work only while the hub confirms the pairing (24 hours by default).',
      'The Linux node pins llama-server, its libraries and every chat model file, and accepts only tuning flags in a chat model\'s arguments; after an intended upgrade run kinherd-node pin --reset.',
      'On Linux and macOS llama-server runs in a sandbox on a private socket, with its own memory cap; a chat model whose sandbox cannot be confirmed serves only its owner.',
      'Chat models can use speculative decoding with a pinned draft model, and recipes can ask for a minimum disk read speed.',
      'The phone app can run chat models on the device with llama.cpp, streamed over the hub link and a local endpoint. It is off unless you turn it on; the TV app is unchanged.',
      'Image recipes report where the time goes, stage by stage.',
      // 0.3.1 was tagged but never distributed (its entry stays unpublished), so its changes are listed here too
      'The home screen says "Paused" with the reason instead of a green "Serving" while the owner protections hold the device back, and trusting a publisher key is confirmed and saved.',
      'Pairing again never turns automatic recipes on; a first pairing starts with them off and the app asks you to choose recipes. Errors about device limits, port clashes and failed recipes are in plain words.',
      'Devices report their installed models while paused, and sealed answers no longer name the device that served them.',
      'Self-hosted hubs and install.sh no longer trust the DEV publisher key by default; set AIGW_TRUST_DEV_KEY=true to keep it.',
    ],
  },
  {
    date: '2026-11-25',
    tag: 'node-v0.3.1',
    published: false, // tagged; remove once the signed release is on the hub
    title: 'Clearer trust, recipes and serving state on the phone',
    areas: ['node', 'android', 'security'],
    items: [
      'The home screen says "Paused" with the reason (for example the screen is on) instead of a green "Serving" while the owner protections hold the device back.',
      'Trusting a publisher key is confirmed on screen and saved; a recipe refused for that key is tried again after you trust it.',
      'Pairing again never turns automatic recipes on. A first pairing starts with them off, and the app asks you to choose recipes for the device.',
      'The hub address field starts empty, and the app explains device limits, port clashes and failed recipes in plain words.',
      'Devices report their installed models while paused, so you can share them before they serve.',
      'Sealed answers no longer name the device that served them, and devices accept the seller alias other buyers see.',
      'Self-hosted hubs and install.sh no longer trust the DEV publisher key by default; set AIGW_TRUST_DEV_KEY=true to keep it.',
    ],
  },
  {
    date: '2026-11-22',
    tag: 'node-v0.3.0',
    title: 'Kinherd: the new name and a new release key',
    areas: ['node', 'android', 'security'],
    items: [
      'The project is now Kinherd. The Linux node is kinherd-node (aigw-node keeps working as a link), the admin CLI is kinherd, and the Android app is dev.kinherd.app, a new app: install it, pair it again, then remove the old one.',
      'Releases are signed with the new Kinherd release key. Nodes learned to trust it through a trust update signed by the previous key, so existing nodes update without being paired again.',
      'install.sh and the release tooling default to the kinherd/kinherd repository.',
    ],
  },
  {
    date: '2026-11-20',
    tag: 'node-v0.2.10',
    title: 'A node in three commands',
    areas: ['node', 'android'],
    items: [
      'aigw-node pair, install and up take a machine from nothing to a serving node: pair with the hub, install the service (systemd on Linux, launchd on macOS), then add the chat models found on the machine and wait until the hub has the node online. Each command is safe to run again.',
      'A "tools" setting on a chat model starts llama.cpp with its chat template, so tool calls work on the Anthropic, Responses and chat completions APIs.',
      'The Android app starts serving when it is opened, also on TVs whose firmware blocks apps from starting themselves after an update.',
    ],
  },
  {
    date: '2026-11-20',
    title: 'Anthropic Messages and OpenAI Responses APIs, tool calls',
    areas: ['hub'],
    items: [
      'Chat models on your nodes now also answer the Anthropic Messages API (/anthropic/v1/messages, streaming and tool use included), so clients built for it can point at the hub.',
      'The OpenAI Responses API (/openai/v1/responses) works on the same models, stateless: every request carries its whole conversation.',
      'Tool calls pass through to llama.cpp on every API, with limits on the number and size of tools, and streamed tool calls are indexed the way OpenAI SDKs expect.',
      'The same keys, scopes, local-only rule, quotas and audit apply as on chat completions.',
    ],
  },
  {
    date: '2026-11-20',
    tag: 'node-v0.2.9',
    title: 'Nodes stay on the LAN address that answers',
    areas: ['hub', 'node', 'android'],
    items: [
      'The hub advertises only the LAN address of the interface that carries its default route (lan.allInterfaces restores all interfaces; an optional CIDR allow list narrows what is advertised), so nodes no longer spend a dial on an address they cannot reach.',
      'When a node has fallen back to the public URL, its check for the LAN path backs off: the interval doubles after each round without an answer, from 2 up to 30 minutes, on the Android app and the Linux node.',
    ],
  },
  {
    date: '2026-11-20',
    title: 'Free, with no paid tiers',
    areas: ['website'],
    items: ['The website now says what is true today: the hub and the nodes are free to run, and the software has no paid tiers. (The separate hosted service, Kinherd Cloud, is not part of the software; the pricing page was removed later.)'],
  },
  {
    date: '2026-11-20',
    title: 'Website live, served by the hub',
    areas: ['website', 'hub'],
    items: [
      'The website, documentation, compatibility registry and in-browser demo are public. The hub serves them itself for every path no API route claims.',
      'Strict Content Security Policy with hashed inline scripts, precompressed files and atomic deploys with rollback.',
      'Download links always point at the current stable release through /downloads/latest/.',
    ],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.8',
    title: 'End-to-end sealing, chat models and signed checksums',
    areas: ['node', 'android', 'security'],
    items: [
      'Nodes open end-to-end sealed requests (HPKE, per-node job keys); the hub forwards a sealed body without being able to read it.',
      'The Linux node runs chat models through a managed llama-server and streams the answer back through the hub.',
      'Release checksums are signed (SHA256SUMS.sig) and verified by the installer and the node before an update.',
      'Automatic benchmarks wait until the device owner’s protections allow them (nothing loads while the node is paused).',
    ],
  },
  {
    date: '2026-11-19',
    title: 'End-to-end sealing',
    areas: ['hub', 'sdk', 'security'],
    items: [
      'Clients can seal a request to the node that runs it. The hub routes, meters and audits the job but cannot read the prompt or the answer.',
      'Client helpers for Go, Python and the Android library, with shared test vectors; they refuse to send without a pinned node key.',
    ],
  },
  {
    date: '2026-11-19',
    title: 'OpenAI-compatible chat on your own devices',
    areas: ['hub', 'node', 'sdk'],
    items: [
      'POST /openai/v1/chat/completions runs on chat models served by your nodes, streamed or not, under the same keys, scopes and quotas as every other call.',
      'Thin Python and JavaScript helpers on top of the official OpenAI clients.',
    ],
  },
  {
    date: '2026-11-19',
    title: 'Trusted groups',
    areas: ['hub'],
    items: [
      'Accounts can share their devices with family and friends in a trusted group; your own devices are always tried first.',
      'Invitations are capped per inviter, so one account cannot flood someone else’s invitations.',
    ],
  },
  {
    date: '2026-11-19',
    title: 'Self-service accounts with passkeys',
    areas: ['hub', 'security'],
    items: [
      'Sign in at /account with a passkey, with recovery codes for a lost device. No passwords.',
      'Owner dashboard: create client keys, pair devices and see their status.',
      'Operator controls for accounts and invitations at /admin/accounts.',
    ],
  },
  {
    date: '2026-11-19',
    title: 'Signed releases and safer installs',
    areas: ['hub', 'node', 'security'],
    items: [
      'Every release ships a signed SHA256SUMS; the hub checks the signature when a release is uploaded, and install.sh verifies it again on the device.',
      'The installer refuses downgrades and stops when a signature, checksum or version cannot be verified.',
    ],
  },
  {
    date: '2026-11-19',
    title: 'Zero-config LAN and a trusted public registry',
    areas: ['hub', 'node'],
    items: [
      'The hub listens on the LAN by default and announces itself over mDNS, so a Linux node can find it for pairing without typing an address. Discovered hubs are never trusted automatically: pairing checks the certificate fingerprint.',
      'The public registry decides a device by its hardware probe fingerprint, and the operator marks which owners’ results count as trusted.',
    ],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.7',
    title: 'Android start-up fix',
    areas: ['android'],
    items: ['Release builds keep their local databases intact, which fixes a crash at start on phones.'],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.6',
    title: 'Check for updates on demand',
    areas: ['android'],
    items: ['Settings > Version can check for an app update right away instead of waiting for the next scheduled check.'],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.5',
    title: 'In-app update test release',
    areas: ['android'],
    items: ['A release with no code changes, published to exercise the in-app update path end to end.'],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.4',
    title: 'Publisher keys survive restarts',
    areas: ['android'],
    items: [
      'Publisher keys the hub offers to a device stay pending across restarts until the owner answers.',
      'Offers lost on devices paired with 0.2.3 are recovered from the hub.',
    ],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.3',
    title: 'TV home screen fix',
    areas: ['android'],
    items: ['The TV home screen shows the recent jobs card again; the release build had crashed on the TV.'],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.2',
    title: 'Same-device calls across signing keys',
    areas: ['android'],
    items: ['Apps on the same device can call the gateway over IPC when they are signed by a known key, not only by the gateway’s own key.'],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.1',
    title: 'Permanent release signing key',
    areas: ['android'],
    items: ['Release APKs are signed with the permanent release key, so later versions install as updates.'],
  },
  {
    date: '2026-11-19',
    tag: 'node-v0.2.0',
    title: 'Self-updating nodes',
    areas: ['node', 'android'],
    items: [
      'First release with self-update: nodes fetch new versions from their own hub, try them and roll back if the new version does not come up.',
      'The hub serves installs and updates itself (one-line install for Linux nodes).',
    ],
  },
  {
    date: '2026-11-18',
    title: 'Public registry, waitlist and packaging',
    areas: ['hub'],
    items: [
      'Public read-only registry (GET /public/v1/registry) and a waitlist endpoint, with a CORS allow-list and per-IP limits. (The website no longer has a waitlist.)',
      'GET /v1/nodes is redacted for non-admin keys; /metrics on the public port is admin-only.',
      'Distroless hub image, Docker Swarm stack and a deploy script that verifies the live commit.',
    ],
  },
  {
    date: '2026-11-18',
    title: 'Server hub and outbound nodes',
    areas: ['hub', 'node'],
    items: [
      'Go server edition of the hub: SQLite store, virtual keys (scopes, rate limits, daily quotas, budgets), audit and usage, admin dashboard.',
      'OpenAI-compatible API: /openai/v1/models, /embeddings (image data URLs) and /chat/completions passthrough to a configured provider.',
      'Nodes connect over an outbound WebSocket: no inbound port, works behind NAT and on mobile data.',
      'Router: loaded models first, then the lowest measured latency, then the fewest in flight; failover on transport errors.',
      'Compatibility registry: nodes file their benchmark results (works / works with tweaks / fails) automatically.',
    ],
  },
  {
    date: '2026-11-18',
    title: 'Multi-model gateway, TV support and the client library',
    areas: ['android', 'sdk'],
    items: [
      'Model packages (manifest schema 1, SHA-256 verified), per-model scheduler with bounded queues, memory budget, lazy load and idle unload.',
      'Two runtime builds: LiteRT 2 for phones (GPU / NPU / CPU) and LiteRT 1.4 + NNAPI for 32-bit TVs.',
      'Fixed 9 s NNAPI runs on the TV; EfficientNet-Lite4 now runs in about 22 ms on its NPU. Per-request timing breakdown in every answer.',
      'Same-device Binder IPC with a signature permission, and the Android client library (IPC, then hub, then app fallback).',
      'mDNS discovery of other gateways, never trusted automatically.',
    ],
  },
  {
    date: '2026-11-18',
    title: 'First prototype',
    areas: ['android'],
    items: [
      'Single-model gateway on a Pixel 7 Pro: HTTPS with per-client tokens, LAN-only binding, rate limits.',
      'CLIP ViT-L/14-336 (fp16 weights, 582 MB) on the GPU: about 1.5 s per photo, embeddings identical to the fp32 original (cosine 1.000).',
    ],
  },
];

const slug = (s: string) =>
  s
    .toLowerCase()
    .replace(/[’']/g, '')
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-|-$/g, '');

/** Stable anchor id: the tag for releases, date + title otherwise. Used in the page (#id) and as the Atom entry id. */
export function entryId(e: ChangelogEntry): string {
  return e.tag ?? `${e.date}-${slug(e.title)}`;
}

/** Version shown for a node release ("0.2.9" for node-v0.2.9). */
export function tagVersion(tag: string): string {
  return tag.replace(/^node-v/, '');
}

const esc = (s: string) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');

/** Atom 1.0 feed of the entries. `updated` is the newest entry's date, so the output only changes with the data. */
export function atomFeed(list: ChangelogEntry[], opts: { siteUrl: string; name: string }): string {
  const base = opts.siteUrl.replace(/\/+$/, '');
  const page = `${base}/changelog/`;
  const self = `${base}/changelog.xml`;
  list = publishedEntries(list);
  const updated = `${list[0]?.date ?? '1970-01-01'}T00:00:00Z`;
  const items = list
    .map((e) => {
      const id = entryId(e);
      const title = e.tag ? `${e.tag}: ${e.title}` : e.title;
      const html = `<ul>${e.items.map((i) => `<li>${esc(i)}</li>`).join('')}</ul>`;
      return [
        '  <entry>',
        `    <id>${esc(`${page}#${id}`)}</id>`,
        `    <title>${esc(title)}</title>`,
        `    <link rel="alternate" type="text/html" href="${esc(`${page}#${id}`)}"/>`,
        `    <updated>${e.date}T00:00:00Z</updated>`,
        ...e.areas.map((a) => `    <category term="${a}" label="${esc(AREA_LABEL[a])}"/>`),
        `    <content type="html">${esc(html)}</content>`,
        '  </entry>',
      ].join('\n');
    })
    .join('\n');
  return `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <id>${esc(page)}</id>
  <title>${esc(`${opts.name} changelog`)}</title>
  <subtitle>What shipped, newest first.</subtitle>
  <link rel="self" type="application/atom+xml" href="${esc(self)}"/>
  <link rel="alternate" type="text/html" href="${esc(page)}"/>
  <updated>${updated}</updated>
  <author><name>${esc(opts.name)}</name></author>
${items}
</feed>
`;
}
