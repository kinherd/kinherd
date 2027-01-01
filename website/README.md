# Website

The product website, docs portal, compatibility registry and live demo. Static Astro 7 site with React 19 islands,
Tailwind CSS 4 and Starlight for `/docs`. TypeScript strict, pnpm.

## Rebrand and domain switch

Every brand and domain value is one line in the block at the top of [`src/site.config.ts`](src/site.config.ts)
(`pick('<default>', 'PUBLIC_…')`): change the default there, or set the env var at build time. Canonical URLs, OG
images, JSON-LD, sitemap, robots.txt, security.txt, the footer, the legal notices and the CSP all follow. The
lockup (mark and outlined wordmark) is drawn inline by [`src/components/Logo.astro`](src/components/Logo.astro); its SVG
sources and the other proposed variants are in [`../tools/brand/kinherd/`](../tools/brand/kinherd/), and
`public/favicon.svg` is the mark.

| Setting | Env var | Default |
|---|---|---|
| product name | `PUBLIC_BRAND_NAME` | `Kinherd` |
| "is a working name" notes | `PUBLIC_BRAND_WORKING_NAME` (`1` shows them) | `0` |
| website origin | `PUBLIC_SITE_URL` (or `SITE_URL`) | `https://kinherd.dev` |
| project line (footer, legal notices) | `PUBLIC_OPERATOR` | `an open-source project` |

The site is the open-source project's site only: no pricing, sign-up or waitlist, and no company, personal name or postal
address. Security reports go to `site.securityEmail`, named on `/security/`, which security.txt points at. The link to the
hosted service (`cloudLink` in `src/lib/nav.ts`) is in the header, in the footer and once in the first screen of the home
page; `tests/links.test.ts` allows no other and checks that nothing links to `/pricing` or `/waitlist`.

**Files only.** The pages call no hub. The registry shows `src/data/registry.snapshot.json`, a copy of
`../server/seed/registry.json`; after a change there run `pnpm sync:registry` (`tests/registry.test.ts` compares the two).

**Placeholder guard.** `pnpm build` ends with `scripts/check-placeholders.mjs`, which fails when `dist/` (HTML, XML,
txt) still contains `*.example.com` hosts or bracket placeholders such as `[Company name, to be decided]` or
`[address]` (code samples in the docs are ignored). The current build has none. `SITE_ALLOW_PLACEHOLDERS=1` turns
failures into warnings for preview builds. Run it alone with `pnpm placeholders`.

## Commands

```sh
corepack enable                 # pnpm 12.17.0 from packageManager
pnpm install
pnpm dev                        # http://localhost:4321 (fetches the demo model once)
pnpm build                      # dist/ + build/security-headers.conf (CSP with inline-script hashes) + dist/healthz.json
pnpm check                      # astro check (TypeScript, Astro, MDX)
pnpm test                       # Vitest: registry logic, sandbox routing, preprocessing, components, changelog
pnpm test:e2e                   # Playwright against dist/ served with the production headers (build first)
pnpm links                      # links, anchors and addresses of the built site and the sources (--external also asks other sites)
pnpm sync:registry              # refresh src/data/registry.snapshot.json from ../server/seed/registry.json
pnpm sync:docs                  # re-import the pages that come from ../docs (list: scripts/sync-docs.mjs)
```

| Variable | Where | Meaning |
|---|---|---|
| `PUBLIC_SITE_URL`, `SITE_URL` | build | canonical origin (default from site.config.ts); other brand variables above |
| `SITE_ALLOW_PLACEHOLDERS=1` | build | preview build: report placeholders as warnings instead of failing |
| `PUBLIC_SKIP_MODEL=1` | build | hide "Join as a node" |
| `SKIP_MODEL_DOWNLOAD=1` | build | do not download the demo model |
| `E2E_SKIP_MODEL=1` | e2e | skip the in-browser model test |

## Changelog

[`/changelog/`](src/pages/changelog.astro) and its Atom feed [`/changelog.xml`](src/pages/changelog.xml.ts) (static,
no third-party service, linked from the page head) are both built from [`src/data/changelog.ts`](src/data/changelog.ts).
To add an entry, put an object at the **top** of `entries`:

```ts
{
  date: '2026-11-20',            // the day it shipped, YYYY-MM-DD; for a release, the tag's date
  tag: 'node-v0.2.9',            // node releases only (Android app + Linux node); omit for hub/website milestones
  title: 'Short headline in the user\'s terms',
  areas: ['node', 'android'],    // hub | node | android | website | sdk | security
  items: ['One sentence per change: what a user or operator can now do, or what was fixed.'],
},
```

Only what has shipped (no plans, no future dates), our own words, no personal names, emails or internal addresses.
A node release gets its entry **after** its tag: the test wants the tag first, and the tag's date. Until the entry is on
`main`, the website check of the tag and of later commits is red; the release does not wait for that check. A release counts
as shipped once its signed files are on GitHub (docs/UPDATES.md step 4): deploy the commit with the entry after that, not the
tag. An entry that has to be there before gets `published: false`: it satisfies the tag check but the page, the feed and
every other list skip it. When the signed files are there, delete that line and deploy. Releases before this repository's
first tag (up to node-v0.2.10) were tagged in the project's earlier repository; the test does not look for their tags here.
The tag date: `git for-each-ref --format='%(refname:short) %(creatordate:short)' 'refs/tags/node-v*'`.
`tests/changelog.test.ts` checks the order, the dates (none after today), unique anchors, the wording rules and, when
the checkout has the tags (locally, and in CI: the website workflow fetches all tags), that every `node-v*` tag has
an entry with its date. "After today" means after the current day in UTC+14, since tag dates are in the tagger's zone. The anchor of an entry is its tag, or
`<date>-<title slug>` for a milestone; it is also the Atom entry id, so do not rename published titles casually. The
release flow in docs/UPDATES.md has this as its last step.

## Live demo model

MobileNetV2 1.0 int8 (ONNX opset 12, 3.5 MB, Apache-2.0) from the ONNX Model Zoo, run with ONNX Runtime Web 1.31.1
(MIT, WebAssembly, one thread). `scripts/fetch-model.mjs` downloads it at build time from a pinned URL and checks its
SHA-256 (`src/data/sandbox-model.json`); `scripts/copy-ort.mjs` self-hosts the runtime under `/ort/`. Neither is
committed. Labels: ImageNet-1k class names from the same repository. Sample photos: CC0 (`public/samples/ATTRIBUTION.txt`).

## Deploy

`Dockerfile` builds the site and serves it with unprivileged nginx on port 8080 (`ops/nginx/`): one image, no hub, no
database. Build arguments: `COMMIT`, `VERSION`, `SITE_URL`, `SITE_ALLOW_PLACEHOLDERS`. `/healthz` says which commit is live.
nginx sends the headers that postbuild writes to `build/security-headers.conf`, with a Content Security Policy that lists
the hash of every inline script. HSTS and Brotli are left to the CDN or reverse proxy in front.

A hub can serve the same `dist/` next to its API (`web.siteDir` / `AIGW_SITE_DIR`): see
[Website on the hub](../docs/SERVER.md#website-on-the-hub).

## Open for the owner

Decisions the site does not make (none of these appear on the pages as placeholders):

- **Brand**: the product name is Kinherd (`PUBLIC_BRAND_NAME`), with the lockup in `Logo.astro` (sources in
  `tools/brand/kinherd/`) and the accent colours. Package names, the domain and release URLs move separately.
- **Contact**: security reports go to the address on `/security/`; there is no other contact address.
- **Who operates it**: the footer and notices say "an open-source project" (`PUBLIC_OPERATOR`).
- **Legal text**: the privacy, terms and cookie pages are short honest notices, not reviewed legal documents; a
  governing-law clause and a licence for the registry data are still to be decided.
