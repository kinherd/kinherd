// SPDX-License-Identifier: Apache-2.0

import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { androidApp, included, network, pauses, promise } from '../src/lib/facts';
import { cloudDifference } from '../src/lib/nav';
import { site } from '../src/site.config';

// Vitest runs from website/. What the pages say is checked against the code in the rest of the repository.
const repo = join(process.cwd(), '..');
const code = (p: string) => readFileSync(join(repo, p), 'utf8');
const oneLine = (s: string) => s.replace(/^\s*[-*>]\s+/gm, '').replace(/\*\*/g, '').replace(/\s+/g, ' ').replace(/’/g, "'");

// The pages about the software (the changelog is history, the legal notices are separate).
const pages = [
  ...readdirSync('src/pages').filter((f) => f.endsWith('.astro') && f !== 'changelog.astro').map((f) => `src/pages/${f}`),
  'src/pages/security/release-keys.astro',
  'src/pages/registry/index.astro',
  'src/components/ArchitectureDiagram.astro',
  'src/lib/facts.ts',
].map((p) => [p, readFileSync(p, 'utf8')] as const);

describe('claims that were wrong once do not come back', () => {
  it.each(pages)('%s', (_, text) => {
    expect(text).not.toMatch(/no chat models on phones|not on phones yet|Chat needs a Linux or Mac node/i);
    expect(text).not.toMatch(/Android app \(\d+\.\d+(\.\d+)?\)/); // versions live in the changelog
    expect(text).not.toMatch(/no port at all|open no port|no network attack surface|nothing listens|adds no listening port/i);
    expect(text).not.toMatch(/router uses (it|the registry)|only way to run it|self-hosted edition|no hosted (hub|version)/i);
    expect(text).not.toMatch(/devices? works? for (the hub|them) only when/i); // a TV also works while people watch
    expect(text).not.toMatch(/(?<!Linux )\bcomputers? works? only/i); // a Mac node cannot see that somebody is using the Mac
    expect(text).not.toMatch(/list can withdraw[^.]*\bkey|updates are installed[^.]*\. A bad one can be withdrawn/i); // it names models and recipes only
    expect(text).not.toMatch(/marketplace|waitlist|\bcredits?\b/i); // this site is about the free software only
    expect(text).not.toMatch(/the gateway|gateway app|virtual key/i); // hub, node, Kinherd app, key
    expect(text).not.toMatch(/[\w,:;.)]\n\s*<(a|code|strong|em)[ >]/); // the build drops this line break: "email" + link became one word
  });
});

describe('one description, one promise', () => {
  const readme = oneLine(code('README.md'));
  it('README.md has the site’s description, its promise and the difference to Kinherd Cloud', () => {
    for (const s of [site.description, cloudDifference, ...promise]) expect(readme).toContain(oneLine(s));
  });
  it('the description fits a search result', () => expect(site.description.length).toBeLessThanOrEqual(155));
});

describe('facts match the code', () => {
  it('the direct port and its default', () => {
    const conf = code('app/src/main/java/dev/kinherd/app/config/GatewayConfig.java');
    expect(conf).toContain(`range(o, "directPort", ${network.directPort},`);
    expect(conf).toContain('o.has("direct") ? bool(o, "direct") : hubLink != null');
    expect(network.android).toContain(`port ${network.directPort}`);
  });
  it('a Linux or Mac node listens on this computer only', () => {
    const go = readdirSync(join(repo, 'node-linux'), { recursive: true, encoding: 'utf8' }).filter((f) => f.endsWith('.go') && !f.endsWith('_test.go'));
    const listens = go.flatMap((f) => [...code(`node-linux/${f}`).matchAll(/net\.Listen\((.*)\)/g)].map((m) => m[1]));
    expect(listens.length).toBeGreaterThan(0);
    expect(listens.filter((a) => a !== '"tcp", "127.0.0.1:0"')).toEqual([]);
  });
  it('when a phone, a TV and a computer work for the hub', () => {
    const android = code('app/src/main/java/dev/kinherd/app/lifecycle/OwnerProtections.java');
    // charging, screen off, idle minutes, pause at this heat, metered data allowed
    expect(android).toContain('if (television || !hasBattery) return new Rules(true, false, 0, THERMAL_SEVERE, false);');
    expect(android).toContain('return new Rules(true, true, 5, THERMAL_MODERATE, false);');
    expect(pauses.phone).toContain('screen has been off for 5 minutes');
    expect(pauses.tv).toContain('also works while somebody is watching');
    expect(oneLine(code('website/src/content/docs/docs/getting-started/nodes.mdx'))).toContain('a TV pauses when it overheats or is on a metered network');
    expect(code('node-linux/internal/guest/guest.go')).toContain('Policy{RequireAC: true, RequireIdle: true, IdleMinutes: 10,');
    expect(pauses.linux).toContain('unused for 10 minutes');
  });
  it('a Mac node sees keyboard and mouse, but not how busy other programs are', () => {
    const signals = code('node-linux/internal/guest/signals.go');
    expect([...signals.matchAll(/output\([^,"]+, "([^"]+)"/g)].map((m) => m[1])).toEqual(['loginctl', 'ioreg']);
    expect([...signals.matchAll(/s\.ReadFile\("([^"]+)"/g)].map((m) => m[1])).toEqual(['/proc/interrupts', '/proc/stat']); // neither exists on a Mac
    expect(oneLine(code('docs/LLM.md'))).toContain('but not how busy other programs keep the processor');
    expect(pauses.mac).toContain('uses the keyboard, the mouse or the trackpad');
  });
  it('docs/SERVER.md names every path a node key may use', () => {
    const go = code('server/internal/server/native.go').match(/var nodePaths = map\[string\]bool\{([\s\S]*?)\}\n/)![1]!;
    const paths = [...go.matchAll(/"(\/v1\/[^"]+)": true/g)].map((m) => m[1]!);
    expect(paths.length).toBeGreaterThan(9);
    const row = code('docs/SERVER.md').split('\n').find((l) => l.startsWith('| `kind` |'))!;
    expect(paths.filter((p) => !row.includes(p))).toEqual([]);
    for (const p of ['/v1/nodes/register', '/v1/nodes/unpair', '/probe`', '/estimate`']) expect(row).toContain(p); // constants and a pattern in the code
  });
  it('a revocation list names models and recipes, and only a trust update removes a key', () => {
    const top = code('server/internal/revocation/revocation.go').match(/topKeys\s*=\s*map\[string\]bool\{(.*)\}/)![1]!;
    expect([...top.matchAll(/"(\w+)": true/g)].map((m) => m[1])).toEqual(['type', 'schema', 'serial', 'issuedAt', 'notAfter', 'packages', 'recipes', 'note']);
    expect(code('docs/RECIPES.md')).toContain('| `remove` | keyIds.');
  });
  it('Android 11 is the oldest version', () => {
    expect(code('app/build.gradle.kts')).toContain('minSdk = 30'); // API level 30 = Android 11
    expect(androidApp).toContain('Android 11');
  });
  it('no analytics or crash-reporting library is a dependency', () => {
    const files = ['app/build.gradle.kts', 'client/build.gradle.kts', 'server/go.mod', 'node-linux/go.mod', 'mqtt-bridge/go.mod', 'sdk/js/package.json', 'sdk/python/pyproject.toml'];
    for (const f of files) expect(code(f), f).not.toMatch(/analytics|crashlytics|firebase|sentry|posthog|segment\.io|datadog|telemetry/i);
  });
});

describe('the privacy notice', () => {
  it('page views are not logged', () => {
    const conf = readdirSync('ops/nginx').map((f) => readFileSync(`ops/nginx/${f}`, 'utf8')).join('\n');
    expect([...conf.matchAll(/^\s*access_log\s+([^;]+);/gm)].map((m) => m[1])).toEqual(['off']);
  });
});

// One line of the code (or the program's own reference) behind each row of "Everything included" on /product/.
const proof: Record<string, [string, RegExp]> = {
  APIs: ['server/internal/server/messages.go', /\/anthropic\/v1/],
  'Chat with images': ['docs/LLM.md', /`mmproj`/],
  'Local-only keys': ['server/internal/server/local.go', /"X-AIGW-Path"/],
  'Direct connections': ['server/internal/config/config.go', /Direct{Enabled: true/],
  'End-to-end sealing': ['sdk/python/src/kinherd/sealing.py', /def run_sealed/],
  Accounts: ['server/internal/config/config.go', /Accounts{Enabled: true/],
  Groups: ['server/internal/config/config.go', /Groups{Enabled: true}/],
  'Home Assistant and MQTT': ['mqtt-bridge/docker-compose.yml', /mqtt-bridge/],
  'Limits and teams': ['docs/SERVER.md', /`tpmLimit`/],
  Monitoring: ['server/internal/server/server.go', /"\/metrics"/],
  'Device check': ['node-linux/cmd/kinherd-node/main.go', /case "probe"/],
  'Signed models and updates': ['node-linux/internal/config/config.go', /RequireSignature: true/],
  'Client code': ['sdk/js/index.js', /export function client/],
};

describe('everything included', () => {
  it.each(included.map((f) => [f.name, f.doc] as const))('%s is in the code and documented', (name, doc) => {
    const [file, line] = proof[name]!;
    expect(code(file)).toMatch(line);
    const page = `src/content/docs${doc.replace(/\/$/, '')}`;
    expect(doc.startsWith('/') ? existsSync(`${page}.md`) || existsSync(`${page}.mdx`) : existsSync(join(repo, doc))).toBe(true);
  });
});
