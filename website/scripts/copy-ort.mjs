#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Self-host the ONNX Runtime Web WebAssembly binary (same origin; no CDN) in /ort/<version>/, so a cached copy never
// meets another version. It is named ort.bin because caches in front of a site commonly keep .bin files but not .wasm.
import { copyFileSync, existsSync, mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { brotliCompressSync, constants } from 'node:zlib';

const require = createRequire(import.meta.url);
const dist = dirname(require.resolve('onnxruntime-web/ort-wasm-simd-threaded.wasm'));
const { version } = JSON.parse(readFileSync(join(dist, '../package.json'), 'utf8'));
const ort = fileURLToPath(new URL('../public/ort/', import.meta.url));
const out = join(ort, version);
mkdirSync(out, { recursive: true });
for (const old of readdirSync(ort)) if (old !== version) rmSync(join(ort, old), { recursive: true });
copyFileSync(join(dist, 'ort-wasm-simd-threaded.mjs'), join(out, 'ort-wasm-simd-threaded.mjs'));
const bin = join(out, 'ort.bin');
copyFileSync(join(dist, 'ort-wasm-simd-threaded.wasm'), bin);
if (!existsSync(`${bin}.br`)) {
  console.log('copy-ort: compressing the runtime, once per version (about half a minute)');
  writeFileSync(`${bin}.br`, brotliCompressSync(readFileSync(bin), { params: { [constants.BROTLI_PARAM_QUALITY]: 11 } }));
}
console.log(`copy-ort: onnxruntime-web wasm → public/ort/${version}/`);
