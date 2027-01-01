// SPDX-License-Identifier: Apache-2.0

import { readFileSync, statSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { defineConfig } from 'astro/config';
import react from '@astrojs/react';
import sitemap from '@astrojs/sitemap';
import starlight from '@astrojs/starlight';
import tailwindcss from '@tailwindcss/vite';
import { site } from './src/site.config';
import { brandStyle } from './src/lib/brand-style';

// Origin from site.config.ts (PUBLIC_SITE_URL / SITE_URL override it there).
const siteUrl = site.url;

const ort = new URL('./node_modules/onnxruntime-web/', import.meta.url);

export default defineConfig({
  site: siteUrl,
  output: 'static',
  // Astro's default drops a line break between a word and a tag, and the words run together.
  compressHTML: true,
  trailingSlash: 'ignore',
  build: { format: 'directory', inlineStylesheets: 'never' },
  // Prefetch only on hover/focus of links that opt in; no speculative traffic.
  prefetch: false,
  devToolbar: { enabled: false },
  redirects: { '/docs': '/docs/getting-started/introduction/' },
  integrations: [
    starlight({
      title: site.name,
      description: site.description,
      // Docs live under /docs (src/content/docs/docs/**); marketing pages are ordinary Astro pages.
      customCss: ['./src/styles/docs.css'],
      head: [
        { tag: 'style', content: brandStyle() },
        { tag: 'meta', attrs: { property: 'og:image', content: `${siteUrl}/og/docs.png` } },
        { tag: 'meta', attrs: { name: 'twitter:image', content: `${siteUrl}/og/docs.png` } },
      ],
      components: {
        SiteTitle: './src/components/starlight/SiteTitle.astro',
        SocialIcons: './src/components/starlight/HeaderLinks.astro',
        Footer: './src/components/starlight/Footer.astro',
      },
      lastUpdated: false,
      disable404Route: true,
      pagination: true,
      credits: false,
      tableOfContents: { minHeadingLevel: 2, maxHeadingLevel: 3 },
      sidebar: [
        { label: 'Getting started', items: [{ autogenerate: { directory: 'docs/getting-started' } }] },
        { label: 'Concepts', items: [{ autogenerate: { directory: 'docs/concepts' } }] },
        { label: 'API reference', items: [{ autogenerate: { directory: 'docs/api' } }] },
        {
          label: 'Reference',
          items: [
            { slug: 'docs/reference/model-package' },
            { slug: 'docs/reference/chat-models' },
            { slug: 'docs/reference/recipes' },
            { slug: 'docs/reference/revocation' },
            { slug: 'docs/reference/release-keys' },
            { slug: 'docs/reference/node-protocol' },
            { slug: 'docs/reference/security-model' },
            { slug: 'docs/reference/client-library' },
          ],
        },
        { slug: 'docs/troubleshooting' },
      ],
    }),
    react(),
    sitemap({
      filter: (page) => !page.includes('/404'),
    }),
  ],
  vite: {
    plugins: [tailwindcss()],
    resolve: {
      alias: {
        // The non-bundled ONNX Runtime build loads its WebAssembly glue from ort.env.wasm.wasmPaths (/ort/<version>/, copied by
        // scripts/copy-ort.mjs) instead of making Vite emit a second 15 MB copy of the .wasm.
        'onnxruntime-web/wasm': fileURLToPath(new URL('dist/ort.wasm.min.mjs', ort)),
      },
    },
    // For the live demo's download: the runtime's folder under /ort/ and its size, which the progress bar needs.
    define: {
      __ORT_VERSION__: JSON.stringify(JSON.parse(readFileSync(new URL('package.json', ort), 'utf8')).version),
      __ORT_BYTES__: statSync(new URL('dist/ort-wasm-simd-threaded.wasm', ort)).size,
    },
    build: { assetsInlineLimit: 0 },
  },
});
