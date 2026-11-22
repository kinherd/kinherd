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
| hub public URL (API base, install, downloads shown in copy) | `PUBLIC_HUB_URL` | `https://hub.example.com` |
| the hub serves the site and `/public/*` on the site's origin | `PUBLIC_SITE_ON_HUB` (`0` turns it off) | `1` |
| operator line (footer, legal notices) | `PUBLIC_OPERATOR` | `a private, self-hosted beta run by an individual` |

There is no contact email, company, personal name or postal address on the site: the waitlist form is the one
contact channel (`site.contactPath`; security.txt points at it, the security page says how to report through it).

**Same origin.** The hub serves the site itself (below), on `kinherd.dev` as a site-only host (`web.siteOnlyHosts`:
the site plus `/public/*`, nothing else). So the site's calls to `/public/v1/registry`, `/market` and `/waitlist` are
same-origin relative paths (`HUB_BASE` in `src/lib/env.ts`, driven by `site.siteOnHub` / `PUBLIC_SITE_ON_HUB`), need no
CORS, and the CSP keeps `connect-src` and `form-action` at `'self'`. `hubUrl` (`https://hub.example.com`) is only what
the pages show: the API base, the install command, release downloads and the dashboard. The hub must list
`https://kinherd.dev` in `AIGW_PUBLIC_ORIGINS` (set in the hub's deployment): the no-JavaScript waitlist post answers
`303` to `<origin>/waitlist/thanks/` only for a listed origin. With `PUBLIC_SITE_ON_HUB=0` (a site hosted apart from the
hub) the calls go cross-origin to `hubUrl`, postbuild adds the hub's origin to the CSP, and the site's origin must be in
`AIGW_PUBLIC_ORIGINS`.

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
pnpm links                      # link checker over the built site (add -- --external for outbound links)
pnpm sync:registry              # refresh src/data/registry.snapshot.json from ../server/seed/registry.json
pnpm sync:docs                  # re-import docs/NODE_PROTOCOL.md and docs/MODEL_PACKAGE.md into the docs portal
```

| Variable | Where | Meaning |
|---|---|---|
| `PUBLIC_HUB_URL` | build | hub base URL for `/public/v1/registry`, `/public/v1/market` and `/public/v1/waitlist` (default from site.config.ts) |
| `PUBLIC_SITE_URL`, `SITE_URL` | build | canonical origin (default from site.config.ts); other brand variables above |
| `SITE_ALLOW_PLACEHOLDERS=1` | build | preview build: report placeholders as warnings instead of failing |
| `PUBLIC_SKIP_MODEL=1` | build | hide "Join as a node" |
| `SKIP_MODEL_DOWNLOAD=1` | build | do not download the demo model |
| `E2E_SKIP_MODEL=1` | e2e | skip the in-browser model test |

The hub must list the website's origin in `AIGW_PUBLIC_ORIGINS` (CORS). Without it, or when the hub is down, the
registry shows the build-time snapshot and the waitlist form shows a friendly error.

Hub answers the site handles: the registry falls back to the snapshot and says so; `/public/v1/market` answering
`403 market_disabled` (the marketplace is off, the default) shows "Marketplace not open yet" on /product/#marketplace,
an open market shows the listed models, anything else shows "not open yet" plus "could not check the live status";
the waitlist maps 400/403/404/429/5xx and network errors to messages. Without JavaScript the waitlist form posts
straight to the hub, which answers `303` to `/waitlist/thanks/`. The site does not call `/public/v1/estimate` yet.

**Downloads.** [`/download/`](src/pages/download.astro) links the APKs and `SHA256SUMS(.sig)` through the hub's
`/downloads/latest/<file>` (a `302` to the stable channel's current release, docs/UPDATES.md) and shows
`curl -fsSL https://hub.example.com/install.sh | sh` for Linux nodes. The link checker skips the hub-owned paths
(`/downloads/`, `/updates/`, `/install.sh`, `/public/`, `/admin`, `/account`, `/v1`, `/openai`).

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
A node release gets its entry together with its tag, because CI checks that every tag has one. It counts as shipped
once its signed release and update manifest are published on the hub (docs/UPDATES.md step 4): deploy the website
after that. Releases before this repository's first tag (up to node-v0.2.10) were tagged in the project's earlier
repository; the test does not look for their tags here.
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

## Deploy: served by the hub

The hub serves `dist/` itself for every path no hub route claims (`web.siteDir` / `AIGW_SITE_DIR`,
`server/internal/server/site.go`, docs/SERVER.md "Website on the hub"): no extra service and no extra proxy route.
API paths (`/v1`, `/openai`, `/admin`, `/account`, `/public`, `/downloads`, `/updates`, `/install.sh`, `/healthz`,
…) always win; the site's own build info is at `/healthz.json`.

A deploy builds the site (`pnpm build`, with `GIT_COMMIT` set to the short commit), uploads `dist/` to
`<site>/releases/<sha>/` on the server, makes it world-readable and renames a new relative symlink over
`<site>/current` (atomic: requests see the old or the new build, never a mix). Mount `<site>` read-only at `/site`
and set `AIGW_SITE_DIR=/site/current`; the parent is mounted because Docker resolves a mounted symlink once, at
container start. The hub resolves the symlink per request, so a site deploy needs no hub restart. Poll
`/healthz.json` until it reports the new commit.

What the hub sends, ported from an nginx config: GET/HEAD only, no listings, dotfiles 404 except `/.well-known/`,
`/x/` → `x/index.html` and `/x` → `x`, `x.html`, `x/index.html`, `404.html` with 404, precompressed `.br`/`.gz`
(postbuild writes both; `.br` up to 4 MB), `Cache-Control` immutable for `/_astro/`, a week for `/ort/ /models/
/pagefind/ /fonts/`, a day for `/og/`, revalidate for HTML, and the CSP that postbuild computed (with the inline
script hashes) from `dist/.site-csp.txt`, plus `X-Frame-Options`, `Referrer-Policy`, `Permissions-Policy`, COOP/CORP.
HSTS is left to the CDN or reverse proxy in front. Site requests are not written to the hub's audit log.

## Open for the owner

Decisions the site does not make (none of these appear on the pages as placeholders):

- **Brand**: the product name is Kinherd (`PUBLIC_BRAND_NAME`), with the lockup in `Logo.astro` (sources in
  `tools/brand/kinherd/`) and the accent colours. Package names, the domain and release URLs move separately.
- **Domain**: the site lives at `kinherd.dev` (served by the hub as a site-only host); the hub API, install and release
  URLs stay at `hub.example.com` until a later migration release (`PUBLIC_HUB_URL`, `publicBase`).
- **Contact**: there is no public address; the waitlist form is the only channel (also for security reports). A
  real contact address (and `Contact: mailto:` in security.txt) if wanted.
- **Who operates it**: the footer and notices say "a private, self-hosted beta run by an individual"
  (`PUBLIC_OPERATOR`); a company name, an address or an imprint if one becomes necessary.
- **Legal text**: the privacy, terms and cookie pages are short honest notices for a private beta, not reviewed legal
  documents; a waitlist retention period, a governing-law clause, a licence for the registry data and the software
  licence are still to be decided.
- **Pricing**: no prices ("Free", "Coming soon", "Contact us").
- **Source repository**: `repoUrl` is empty until the open-source release; the release files on GitHub are private.
