// SPDX-License-Identifier: Apache-2.0

import { existsSync, readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { androidApp, included, network, promise } from '../src/lib/facts';
import { cloudDifference } from '../src/lib/nav';
import { site } from '../src/site.config';

// Vitest runs from website/. What the pages say is checked against the code in the rest of the repository.
const repo = join(process.cwd(), '..');
const code = (p: string) => readFileSync(join(repo, p), 'utf8');
const oneLine = (s: string) => s.replace(/^\s*[-*>]\s+/gm, '').replace(/\*\*/g, '').replace(/\s+/g, ' ').replace(/’/g, "'");

// The pages about the software (the changelog is history, the legal notices are separate).
const pages = [
  ...readdirSync('src/pages').filter((f) => f.endsWith('.astro') && !['changelog.astro', 'download.astro', 'sandbox.astro'].includes(f)).map((f) => `src/pages/${f}`),
  'src/pages/security/release-keys.astro',
  'src/components/ArchitectureDiagram.astro',
  'src/lib/facts.ts',
].map((p) => [p, readFileSync(p, 'utf8')] as const);

describe('claims that were wrong once do not come back', () => {
  it.each(pages)('%s', (_, text) => {
    expect(text).not.toMatch(/no chat models on phones|not on phones yet|Chat needs a Linux or Mac node/i);
    expect(text).not.toMatch(/Android app \(\d+\.\d+(\.\d+)?\)/); // versions live in the changelog
    expect(text).not.toMatch(/no port at all|open no port|no network attack surface|nothing listens|adds no listening port/i);
    expect(text).not.toMatch(/router uses (it|the registry)|only way to run it|self-hosted edition|no hosted (hub|version)/i);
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
  it('Android 11 is the oldest version', () => {
    expect(code('app/build.gradle.kts')).toContain('minSdk = 30'); // API level 30 = Android 11
    expect(androidApp).toContain('Android 11');
  });
  it('no analytics or crash-reporting library is a dependency', () => {
    const files = ['app/build.gradle.kts', 'client/build.gradle.kts', 'server/go.mod', 'node-linux/go.mod', 'mqtt-bridge/go.mod', 'sdk/js/package.json', 'sdk/python/pyproject.toml'];
    for (const f of files) expect(code(f), f).not.toMatch(/analytics|crashlytics|firebase|sentry|posthog|segment\.io|datadog|telemetry/i);
  });
});

// One line of the code (or the program's own reference) behind each row of "Everything included" on /product/.
const proof: Record<string, [string, RegExp]> = {
  APIs: ['server/internal/server/messages.go', /\/anthropic\/v1/],
  'Chat with images': ['docs/LLM.md', /`mmproj`/],
  'Local-only keys': ['server/internal/server/local.go', /"X-AIGW-Path"/],
  'Direct connections': ['server/internal/config/config.go', /Direct{Enabled: true/],
  'End-to-end sealing': ['sdk/python/aigw_sealing.py', /def run_sealed/],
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
