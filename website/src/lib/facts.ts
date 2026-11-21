// SPDX-License-Identifier: Apache-2.0

/**
 * Measured numbers used in marketing copy. Every number here comes from docs/CONCEPT.md, the README or the
 * registry seed (server/seed/registry.json), measured on the owner's own devices in November 2026. Do not add a
 * number that has not been measured.
 */
export interface Fact {
  value: string;
  label: string;
  detail: string;
}

export const measured: Fact[] = [
  {
    value: '22 ms',
    label: 'EfficientNet-Lite4 on a TV NPU',
    detail: 'Invoke p50 on a TCL Google TV (MediaTek MT9689, MDLA via NNAPI). ~72 ms for the full request: decode, render, pack, invoke.',
  },
  {
    value: '1.45 s',
    label: 'CLIP ViT-L/14-336 on a phone GPU',
    detail: 'Per image on a Pixel 7 Pro (Tensor G2, Mali-G710) via LiteRT, two views. 1.65 s round trip from a Mac on the LAN.',
  },
  {
    value: '1.000000',
    label: 'Cosine similarity through the hub',
    detail: 'The same image embedded through the hub and directly on the node gives the identical vector. fp16 weights match the fp32 original at cosine 1.000.',
  },
  {
    value: '0 ports',
    label: 'Opened at home',
    detail: 'Nodes dial out to the hub over one WebSocket. They work behind NAT and on mobile data.',
  },
];

export const lessons = {
  fuse: 'Loading a model by path from shared storage let SELinux block the TV’s NN HAL from reading the FUSE file. NNAPI then silently fell back to its CPU reference path: ~9 s per image instead of ~22 ms. Loading from a memory-mapped buffer fixed it.',
};
