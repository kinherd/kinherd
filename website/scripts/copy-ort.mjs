#!/usr/bin/env node
// SPDX-License-Identifier: Apache-2.0

// Self-host the ONNX Runtime Web WebAssembly binary (served from /ort/, same origin; no CDN).
import { copyFileSync, mkdirSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const require = createRequire(import.meta.url);
const dist = dirname(require.resolve('onnxruntime-web/ort-wasm-simd-threaded.wasm'));
const out = fileURLToPath(new URL('../public/ort/', import.meta.url));
mkdirSync(out, { recursive: true });
for (const f of ['ort-wasm-simd-threaded.wasm', 'ort-wasm-simd-threaded.mjs']) copyFileSync(join(dist, f), join(out, f));
console.log('copy-ort: onnxruntime-web wasm → public/ort/');
