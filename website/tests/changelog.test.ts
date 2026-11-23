// SPDX-License-Identifier: Apache-2.0

import { execFileSync } from 'node:child_process';
import { describe, expect, it } from 'vitest';
import { atomFeed, entries, entryId, publishedEntries, type ChangelogEntry } from '../src/data/changelog';

// The latest calendar day anywhere (UTC+14): tag dates are in the tagger's zone, which can be ahead of UTC.
const latestToday = (now = Date.now()) => new Date(now + 14 * 3600e3).toISOString().slice(0, 10);
const today = latestToday();

/** node-v* tags with their dates from the repository, or null when git or the tags are not available (CI tarballs). */
function gitNodeTags(): Map<string, string> | null {
  try {
    const out = execFileSync(
      'git',
      ['for-each-ref', '--format=%(refname:short) %(creatordate:short)', 'refs/tags/node-v*'],
      { stdio: ['ignore', 'pipe', 'ignore'] },
    ).toString();
    const m = new Map(
      out
        .split('\n')
        .filter(Boolean)
        .map((l) => l.split(' ') as [string, string]),
    );
    return m.size ? m : null;
  } catch {
    return null;
  }
}

describe('changelog data', () => {
  it('has valid dates, none in the future, newest first', () => {
    expect(entries.length).toBeGreaterThan(0);
    for (const e of entries) {
      expect(e.date, e.title).toMatch(/^\d{4}-\d{2}-\d{2}$/);
      expect(Number.isNaN(Date.parse(e.date)), e.date).toBe(false);
      expect(e.date <= today, `${e.title} is dated in the future`).toBe(true);
    }
    const dates = entries.map((e) => e.date);
    expect(dates).toEqual([...dates].sort().reverse());
  });

  it('has unique ids, well-formed tags, areas and items', () => {
    const ids = entries.map(entryId);
    expect(new Set(ids).size).toBe(ids.length);
    for (const e of entries) {
      if (e.tag) expect(e.tag).toMatch(/^node-v\d+\.\d+\.\d+$/);
      expect(e.areas.length, e.title).toBeGreaterThan(0);
      expect(e.items.length, e.title).toBeGreaterThan(0);
    }
    // releases are ordered by version too
    const tags = entries.filter((e) => e.tag).map((e) => e.tag!.replace('node-v', '').split('.').map(Number));
    const cmp = (a: number[], b: number[]) => a[0]! - b[0]! || a[1]! - b[1]! || a[2]! - b[2]!;
    expect(tags).toEqual([...tags].sort(cmp).reverse());
  });

  it('only lists shipped things, without personal details', () => {
    const text = JSON.stringify(entries).toLowerCase();
    for (const banned of ['coming soon', 'planned', 'roadmap', 'will be', 'todo', 'tbd']) expect(text).not.toContain(banned);
    expect(text).not.toMatch(/[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}/); // no email addresses
    expect(text).not.toMatch(/\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b/); // no internal IPs
  });

  it('has an entry, with the tag date, for every node release tag in the repository', (ctx) => {
    const tags = gitNodeTags();
    if (!tags) return ctx.skip();
    const byTag = new Map(entries.filter((e) => e.tag).map((e) => [e.tag!, e.date]));
    for (const [tag, date] of tags) {
      expect(byTag.has(tag), `missing changelog entry for ${tag}`).toBe(true);
      expect(byTag.get(tag), tag).toBe(date);
    }
    // releases before this repository's first tag were tagged in the project's earlier repository
    const ver = (t: string) => t.replace('node-v', '').split('-')[0]!.split('.').map(Number);
    const older = (a: number[], b: number[]) => a[0]! - b[0]! || a[1]! - b[1]! || a[2]! - b[2]!;
    const first = [...tags.keys()].map(ver).sort(older)[0]!;
    for (const tag of byTag.keys()) {
      if (older(ver(tag), first) < 0) continue;
      expect(tags.has(tag), `${tag} is not a tag in this repository`).toBe(true);
    }
  });
});

describe('latestToday', () => {
  it('accepts a day already begun east of UTC, but not the day after', () => {
    // 23:30 UTC on 2026-11-19 is 00:30 on 2026-11-20 in CET: an entry for a tag made then is not in the future.
    const now = Date.parse('2026-11-19T23:30:00Z');
    expect(latestToday(now)).toBe('2026-11-20');
    expect(latestToday(now) < '2026-11-21').toBe(true);
    expect(latestToday(Date.parse('2026-11-19T00:00:00Z'))).toBe('2026-11-19');
  });
});

describe('atomFeed', () => {
  const sample: ChangelogEntry[] = [
    { date: '2026-11-20', tag: 'node-v1.2.3', title: 'A <b> & "c"', areas: ['hub'], items: ['x < y'] },
    { date: '2026-11-19', title: 'Milestone one', areas: ['website', 'sdk'], items: ['first'] },
  ];
  const xml = atomFeed(sample, { siteUrl: 'https://site.test/', name: 'Gw' });

  it('is a well-formed Atom feed with escaped content', () => {
    const doc = new DOMParser().parseFromString(xml, 'application/xml');
    expect(doc.getElementsByTagName('parsererror')).toHaveLength(0);
    expect(doc.documentElement.namespaceURI).toBe('http://www.w3.org/2005/Atom');
    const items = doc.getElementsByTagName('entry');
    expect(items).toHaveLength(2);
    expect(items[0]!.getElementsByTagName('title')[0]!.textContent).toBe('node-v1.2.3: A <b> & "c"');
    expect(items[0]!.getElementsByTagName('content')[0]!.textContent).toBe('<ul><li>x &lt; y</li></ul>');
    expect(items[0]!.getElementsByTagName('id')[0]!.textContent).toBe('https://site.test/changelog/#node-v1.2.3');
    expect(items[1]!.getElementsByTagName('id')[0]!.textContent).toBe('https://site.test/changelog/#2026-11-19-milestone-one');
    expect(items[1]!.getElementsByTagName('category')).toHaveLength(2);
  });

  it('is deterministic: updated is the newest entry, not the build time', () => {
    expect(xml).toContain('<updated>2026-11-20T00:00:00Z</updated>');
    expect(atomFeed(sample, { siteUrl: 'https://site.test', name: 'Gw' })).toBe(xml);
    expect(xml).toContain('href="https://site.test/changelog.xml"');
  });

  it('leaves out unpublished entries, and takes updated from the newest published one', () => {
    const withDraft: ChangelogEntry[] = [
      { date: '2026-11-22', tag: 'node-v9.9.9', title: 'Draft release', areas: ['node'], items: ['not out yet'], published: false },
      ...sample,
    ];
    const out = atomFeed(withDraft, { siteUrl: 'https://site.test', name: 'Gw' });
    expect(out).not.toContain('node-v9.9.9');
    expect(out).not.toContain('Draft release');
    expect(out).toContain('<updated>2026-11-20T00:00:00Z</updated>');
    expect(out).toBe(atomFeed(sample, { siteUrl: 'https://site.test', name: 'Gw' }));
  });

  it('feeds the real entries without error', () => {
    const real = atomFeed(entries, { siteUrl: 'https://site.test', name: 'Gw' });
    expect(new DOMParser().parseFromString(real, 'application/xml').getElementsByTagName('entry')).toHaveLength(publishedEntries(entries).length);
  });
});

describe('unpublished entries', () => {
  it('are tagged node releases only, and publishedEntries drops exactly them', () => {
    for (const e of entries.filter((x) => x.published === false)) expect(e.tag, e.title).toBeTruthy();
    const out = publishedEntries(entries);
    expect(out.every((e) => e.published !== false)).toBe(true);
    expect(out.length + entries.filter((e) => e.published === false).length).toBe(entries.length);
  });
});
