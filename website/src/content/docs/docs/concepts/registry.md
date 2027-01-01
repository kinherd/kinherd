---
title: "Compatibility registry"
description: "The model × device database: works, works with tweaks, or fails, with latency and the fix."
sidebar:
  order: 4
---

The registry answers "does model X run on device Y, on which accelerator, how fast, and with which fix?". It is filled
by the nodes themselves: every node files what it measured. It is for people to read; the hub does not use it to
[choose a device](/docs/concepts/routing/).

## Status

| Status | Meaning |
|---|---|
| `works` | loaded on the manifest's first-choice accelerator |
| `tweaks` | works, but only after a fallback or a setting (the `tweaks` field says what) |
| `fails` | the model failed to load or run (the `notes` field has the error) |

## Where results come from

- **Automatic (`source: auto`).** After a model's first five runs on its backend, a node sends a `benchmark` frame:
  p50 and p95 of its last 64 runner times (render, pack, invoke, readout, postprocess; no queueing or load), the backend and
  the status. At most every 6 h per model, except right after a model goes from failing to working and after each new
  connection to the hub.
- **Curated (`source: manual`).** Measurements filed with the admin key, and the results from the TV and the Pixel that ship
  with the source.

A newer automatic result for the same model, version, device and backend replaces the older one.

## Reading it

- The *Registry* page of your hub's dashboard: every result on your hub.
- The [registry page](/registry/) of this site: the results that ship with the source
  ([server/seed/registry.json](https://github.com/kinherd/kinherd/blob/main/server/seed/registry.json)), by model and by device.
  Every new hub starts with them.
- API: `GET /v1/registry` (any key) and the public, key-less `GET /public/v1/registry` (see [Public endpoints](/docs/api/public/)).

Example of why the tweaks matter: EfficientNet-Lite4 on the TV's NPU runs in 22 ms, but only when the model is loaded
from a memory-mapped buffer. Loaded by path from shared storage it takes about 9 s, because the vendor driver cannot
read the file and NNAPI silently runs on its CPU reference path.
