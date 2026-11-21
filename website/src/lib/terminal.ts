// SPDX-License-Identifier: Apache-2.0

import { site } from '../site.config';
import type { TermLine } from '../components/Terminal.astro';

const host = new URL(site.hubUrl).host;

/**
 * `kinherd-node pair`, `install` and `up` on a Linux box. Every output line is a format string from
 * node-linux/cmd/kinherd-node (main.go cmdPair, service.go cmdInstall, up.go) and node-linux/internal/setup/wait.go,
 * with example values: the pairing code, the machine, the paths and the GGUF file differ on every machine.
 */
export const nodeSetup: TermLine[] = [
  { cmd: `kinherd-node pair ${host}` },
  { out: '' },
  { out: '  Approve this device on the hub:' },
  { out: '' },
  { out: '      code  K7TQ-3MZA' },
  { out: `      at    ${site.hubUrl}/admin/pair` },
  { out: '' },
  { out: '  The hub will show: Intel NUC11, x86_64, Ubuntu 24.04, 15872 MB RAM' },
  { out: '' },
  { out: '  Waiting (expires in 15 min; Ctrl-C to stop)…' },
  { out: `Paired with home-hub as "nuc" (wss://${host}/v1/nodes/connect). Token saved to /home/me/.config/aigw-node/credentials.json (mode 600).` },
  { out: 'Trusting publisher key(s) 9f5f41fe560113f7; recipes are applied automatically.' },
  { out: 'Next: kinherd-node install   (the service; or: kinherd-node run)   then   kinherd-node up   (chat models, wait until online)' },
  { cmd: 'kinherd-node install' },
  { out: 'wrote /home/me/.config/systemd/user/kinherd-node.service' },
  { out: 'started; `kinherd-node status` shows what it does, `journalctl --user -u kinherd-node -f` its log.' },
  { out: 'To keep it running while you are logged out (headless boxes): loginctl enable-linger $USER' },
  { cmd: 'kinherd-node up --yes' },
  { out: 'backed up config.json to /home/me/.config/aigw-node/config.json.bak-20261120T101502Z' },
  { out: 'added chat model "qwen2.5-1.5b-instruct-q4_k_m": /home/me/models/qwen2.5-1.5b-instruct-q4_k_m.gguf (llama-server /usr/local/bin/llama-server, context 8192, 1 slot(s), ~2986 MB)' },
  { out: 'edit ~/.config/aigw-node/config.json "llm" to change them (docs/LLM.md)' },
  { out: 'waiting for home-hub to report the node online (up to 5m0s; Ctrl-C stops waiting, the node keeps running)…' },
  { out: '  connecting to the hub…' },
  { out: "  online; loading [qwen2.5-1.5b-instruct-q4_k_m]…" },
  { out: 'Online: home-hub has node "nuc".' },
  { out: 'Serving: efficientnet-lite4-int8, qwen2.5-1.5b-instruct-q4_k_m' },
];

export const nodeSetupCaption =
  'The three commands on a Linux box, as text. The output lines are the ones kinherd-node prints; the code, machine, paths and model file are examples.';
