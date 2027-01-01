// SPDX-License-Identifier: Apache-2.0

import { readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';

// Vitest runs from website/.
const read = (p: string) => readFileSync(join(process.cwd(), p), 'utf8');
const xml = read('../app/src/main/res/values/strings.xml');

// Pairing codes are 8 characters (docs/PAIRING.md); the app must state one rule.
describe('app pairing code copy', () => {
  it('uses the same length in the field helper and in the invalid-code error', () => {
    const get = (name: string) => new RegExp(`<string name="${name}">([^<]*)</string>`).exec(xml)![1];
    const helper = get('pair_code_helper');
    const error = get('pairing_problem_invalid_code');
    expect(helper).toMatch(/\b8 letters or digits/);
    expect(error).toMatch(/\b8 letters or digits/);
    expect(error).not.toMatch(/4\S32/);
  });
});

const guideFiles = [...readdirSync(join(process.cwd(), 'src/content/docs/docs/getting-started')).map((f) => `getting-started/${f}`), 'troubleshooting.md'];
const guide = (f: string) => read(`src/content/docs/docs/${f}`);

// Names of buttons and pages in the guides, each as the app or the dashboard shows it.
describe('names the guides use', () => {
  const guides = guideFiles.map(guide).join('\n').replace(/\s+/g, ' ');
  const webDir = '../server/internal/server/web';
  const web = ['templates', 'account']
    .flatMap((dir) => readdirSync(join(process.cwd(), webDir, dir)).filter((f) => f.endsWith('.html')).map((f) => read(`${webDir}/${dir}/${f}`)))
    .join('\n')
    .replace(/\s+/g, ' ');
  const app = xml.replace(/\\'/g, "'").replace(/\s+/g, ' ');

  it.each(['Pair with your hub', 'Scan QR code', 'Enter a pairing code', 'Find the hub on this network', 'It matches', 'Owner protections', 'Chat engine', 'Reset pairing', "Enter your hub's address, the one shown next to the pairing code. It must be an https:// address."])('app: %s', (name) => {
    expect(guides).toContain(name);
    expect(app).toContain(name);
  });

  it.each(['Add device', 'On this network', 'Approve a device', 'New pairing code', 'Create code', 'Approve', 'Create', 'Keys', 'Nodes', 'Models', 'Accounts', 'Overview', 'Download my data', 'Download your data'])('hub: %s', (name) => {
    expect(guides).toContain(name);
    expect(web).toContain(name);
  });
});

// A home hub signs its own certificate. The app accepts it from the QR code or after "Find the hub on this network",
// never for an address typed by hand (PairFragment.submit).
it('the steps for a phone or TV name the way to pair without a camera', () => {
  const steps = /## Android phones and TVs[\s\S]*?<\/Steps>/.exec(guide('getting-started/nodes.mdx'))![0].replace(/\s+/g, ' ');
  expect(steps).toContain('*Find the hub on this network*');
  expect(steps).toContain('fingerprint');
});

// A running node keeps the login and the keys it started with (cmdRun loads them once).
it('every step that pairs a computer again also restarts its node', () => {
  const again = guideFiles.flatMap((f) => guide(f).split(/\n\n|\n(?=- )/)).filter((step) => step.includes('--again'));
  expect(again.length).toBeGreaterThan(0);
  for (const step of again) expect(step).toContain('kinherd-node install --restart');
});

// Once it is paired, the app offers pairing again only after a reset (SettingsFragment, WelcomeFragment).
it.each(['getting-started/image-models.md', 'getting-started/move-between-hubs.md', 'troubleshooting.md'])('%s: a paired phone or TV is reset before it pairs again', (f) => {
  const step = guide(f).split(/\n\n|\n(?=- |\d\. )/).filter((s) => /phone or TV|In the app/.test(s) && /pair[^.]*again|then \*Pair with/.test(s));
  expect(step.length).toBeGreaterThan(0);
  for (const s of step) expect(s).toContain('*Reset pairing*');
});
