---
title: "Chat models (llama.cpp)"
description: "Chat (GGUF) models on Linux and Mac nodes and on Android phones: llama-server, LoRA adapters, the sandbox, gates and the on-device endpoint."
---

<!-- Imported from docs/LLM.md by pnpm sync:docs. Edit the source. -->

A Linux (or macOS) node can serve chat models: `kinherd-node` starts llama.cpp's **`llama-server`** for a GGUF model
as a managed, sandboxed subprocess ([Sandbox](#sandbox)), and the hub offers it on its OpenAI-compatible API:

```
client ── POST /openai/v1/chat/completions ──▶ hub ══ WebSocket (run / chunk / result) ══▶ kinherd-node ── unix socket (or http://127.0.0.1:<port>) ──▶ llama-server
```

The model shows up on `GET /openai/v1/models` with `"task": "chat"` (and is also served on the Anthropic Messages
API and the OpenAI Responses API, [below](#anthropic-messages-and-the-openai-responses-api)); answers stream back chunk by chunk
(`stream: true`), token usage counts against the key's `tpmLimit`, and every hub rule applies (scopes, own nodes
only, *local only* keys, budgets, `X-AIGW-Path` headers, audit). Protocol details: [NODE_PROTOCOL.md](/docs/reference/node-protocol/),
*Chat models and streaming*; API: [SERVER.md](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#openai-compatible-api-base_url--httpshubexamplecomopenaiv1).

## 1. Install llama.cpp

You need a `llama-server` binary from a recent llama.cpp (it must have `/health`, `/v1/chat/completions` and
`--alias`). The build decides the accelerator; the node does not ship or build it.

| Machine | How |
|---|---|
| macOS (Apple Silicon) | `brew install llama.cpp` (built with **Metal**), or a `llama-*-bin-macos-arm64` release from github.com/ggml-org/llama.cpp |
| Linux, CPU | a distribution package if yours has one, a `…-bin-ubuntu-x64` release, or `cmake -B build && cmake --build build -j --target llama-server` |
| Linux, NVIDIA | build with `-DGGML_CUDA=ON` |
| Linux, AMD / Intel / other GPUs | build with `-DGGML_VULKAN=ON` (or `-DGGML_HIP=ON` for ROCm) |

The node names the backend from `llama-server`'s start-up output (`llama.cpp-metal`, `llama.cpp-cuda`,
`llama.cpp-vulkan`, `llama.cpp-rocm`, …; `llama.cpp-cpu` with `gpuLayers: 0`, plain `llama.cpp` when the output
does not say) and reports it to the hub. Check what your build sees with `llama-server --list-devices`.

**A fork as the pinned binary.** Default recipes use stock llama.cpp. A model type that only a fork knows (Ternary
Bonsai's `PQ2_0` needs the PrismML fork, github.com/PrismML-Eng/llama.cpp) runs with that fork as `binary`: you
build it from source and pin it with `binarySha256` (and `librarySha256`; `kinherd-node pin --reset` writes them).
Set `runtime` to its source and tag (`PrismML-Eng/llama.cpp@prism-b12178-03ec600`) so status and proof records
say what it is. Every rebuild changes the digest, so pin again after one; a fork built in your home directory is
shown to the sandbox file by file, never as its whole build directory. Only such a pinned binary may get the
fork's `env` pairs ([llama-server's environment](#llama-servers-environment)).

Download a GGUF model yourself (for example a `Q4_K_M` quantisation of a small instruct model from Hugging Face)
and keep it somewhere the node's user can read, e.g. `~/.local/share/aigw-node/gguf/`.

## 2. Configure the node

The short way: `kinherd-node up` finds `llama-server` and the GGUF files in the usual directories, adds them to
`config.json` with defaults that fit the machine's RAM (backing the file up first and leaving the guest policy as it
is), restarts the service and waits until the hub has the node online with its chat models loaded:

```sh
kinherd-node up                                   # lists what it found and asks
kinherd-node up --yes                             # no questions: the largest model that fits in half the RAM
kinherd-node up --model ~/models/qwen2.5-1.5b-instruct-q4_k_m.gguf --llama-server /usr/local/bin/llama-server
```

What it detects and which defaults it picks: [node-linux/README.md](https://github.com/kinherd/kinherd/blob/main/node-linux/README.md#three-commands-pair-install-up).

By hand: add an `llm` list to `~/.config/aigw-node/config.json` and restart the node (`kinherd-node install --restart`,
or `systemctl --user restart kinherd-node`):

```json
{
  "llm": [
    {
      "id": "qwen2.5-1.5b-instruct",
      "model": "/home/me/.local/share/aigw-node/gguf/qwen2.5-1.5b-instruct-q4_k_m.gguf",
      "binary": "/usr/local/bin/llama-server",
      "contextSize": 8192,
      "parallel": 2,
      "gpuLayers": 99,
      "memoryMB": 2600
    }
  ]
}
```

| Key | Default | Meaning |
|---|---|---|
| `id` | required | model id on the hub (lower case, digits, `.` `_` `-`, ≤ 64) |
| `model` | required unless `url` | path of the `.gguf` file (of a split model its first shard, `…-00001-of-0000N.gguf`) |
| `sha256` | pinned on first use | the model's SHA-256: a hex string, or a list with one per shard of a split model ([Pinning](#pinning)) |
| `binary` | `llama-server` on `$PATH` | the llama-server executable |
| `binarySha256` | pinned on first use | the SHA-256 of `binary` |
| `librarySha256` | | with `binarySha256`: the SHA-256 of each library next to `binary`, by file name (the whole set) |
| `mmproj` | | the multimodal projector `.gguf` of a vision model; with it the model takes `image_url` parts |
| `mmprojSha256` | pinned on first use | the SHA-256 of `mmproj` |
| `vision` | `false` | the model takes images without `mmproj` (an external `url` server) |
| `draft` | | the draft (MTP head) `.gguf` for speculative decoding: the node passes it as `-md`; needs `--spec-type draft-mtp` in `args` ([Speculative decoding](#speculative-decoding)) |
| `draftSha256` | pinned on first use | the SHA-256 of `draft` |
| `lora` | | a LoRA adapter `.gguf` applied to the model: the node passes it as `--lora-scaled <file>:<scale>` ([LoRA adapters](#lora-adapters)) |
| `loraSha256` | pinned on first use | the SHA-256 of `lora` |
| `loraScale` | `1` | the adapter's scale, 0.01 to 2 |
| `env` | | environment pairs for llama-server, only the fixed allowlist and only with `binary` + `binarySha256` ([llama-server's environment](#llama-servers-environment)) |
| `runtime` | | where the pinned binary comes from (`PrismML-Eng/llama.cpp@prism-b12178-03ec600`); a label for status and proof records, needs `binarySha256` |
| `contextSize` | `4096` | `--ctx-size`: llama-server divides it by the slots, so each conversation gets `contextSize` / `parallel`. `kinherd-node up` takes 16384 tokens from 32 GB of memory, 8192 from 12 GB, else 4096; from version 0.3.8 it writes that much for each slot, before it was the total the slots share |
| `parallel` | `1` | `--parallel` slots = requests the node runs at once on this model; `queueSize` more wait, then 429 `busy`. The slots are only used up to `maxInFlight` on the node and `nodes.maxInFlight` on the hub (2 each by default). `kinherd-node up` writes 2 from 16 GB of memory, from version 0.3.8 only when the model and two whole contexts fit in half of it, else 1 |
| `threads` | llama.cpp's | `--threads` |
| `gpuLayers` | llama.cpp's | `--n-gpu-layers` (`0` = CPU only, `99` = everything on the GPU) |
| `tools` | `false` | tool calling ([Tool calls](#tool-calls)): adds `--jinja` to llama-server's arguments (once, also when `args` has it); `--no-jinja` in `args` is then refused |
| `args` | | extra llama-server arguments, last; only the flags in [Extra arguments](#extra-arguments) |
| `port` | a free one | localhost port (only `127.0.0.1` is ever bound), for a llama-server without unix socket support ([Sandbox](#sandbox)) |
| `url` | | use an OpenAI-compatible server you run yourself instead of starting one: `http://<loopback IP or localhost>:<port>`, path empty or `/v1`, no user info |
| `maxTokens` | `4096` | cap on `max_tokens` of one request (set when absent; the hub caps it too, `openai.maxTokens`, but not in a sealed chat) |
| `name`, `version`, `memoryMB` | | shown on the hub (`memoryMB` is what the model needs, weights and KV cache; it is not part of `memoryLimitMB`, and on Linux it raises the default `memoryMaxMB`) |
| `startTimeoutSec` | `300` | time to load the model before it counts as failed |
| `requestTimeoutSec` | `600` | one request on the node |
| `keepLoadedWhenPaused` | `false` | keep llama-server running while the guest policy pauses the node |
| `sandbox` | `auto` | how llama-server is contained: `auto`, `require` or `off` ([Sandbox](#sandbox)) |
| `sandboxReadPaths` | | more paths a Linux sandbox shows llama-server read-only (an odd GPU driver layout; [Sandbox](#sandbox)) |
| `memoryMaxMB` | min(6144, RAM - node cap - 1024); with `memoryMB` at least that + 1024 for the prompt cache (from version 0.3.8) + the larger of 1024 and a quarter of both | llama-server's memory cap in its own systemd unit or scope (Linux; [Sandbox](#sandbox)) |

`kinherd-node status` lists the chat models under *Chat* with their state, backend, pid, restarts, whether their
files are pinned and how llama-server is sandboxed, and on a `launch:` line the speculative decoding type, the
`env` pairs and the `runtime` when a model has them (status.json: `specType`, `env`, `runtime`, `pins.draft`, and
`lastOutput`: llama-server's last 8 output lines, home directory as `~`, without text of a chat).
`kinherd-node gates -llm <id>` checks a configured model end to end (load, chat, reasoning, a tool call, a needle
in 85 % of the context, a speed floor) and prints a proof record ([RECIPES.md](/docs/reference/recipes/#chat-recipe-gates)).

### Pinning

The node checks the files llama-server runs before it starts it. A swapped file is refused.

- **What is pinned.**
  - the model (every shard of a split model), the `mmproj`, the `draft`, the `lora` and the `llama-server` binary;
  - every `.so` / `.dylib` and `.metallib` in the binary's real directory, and `kernels/*.metal` there;
  - llama.cpp's own libraries (`libllama*`, `libggml*`, `libmtmd*`) that the binary links, followed through their
    own links: `LC_LOAD_DYLIB` with `LC_RPATH` on macOS, `DT_NEEDED` with `RUNPATH`/`RPATH`, `/etc/ld.so.conf` and
    the standard and multiarch directories on Linux;
  - llama.cpp's libraries and `.metallib` files in `../lib`, in the directories of the linked libraries, in a
    backend directory compiled into `libggml` when one is found in it, and in Homebrew's `ggml` keg.

  Other libraries (the C library, the CUDA or Vulkan runtime, system frameworks) are not pinned.
- **Symlinks.** Paths are resolved before the check, and llama-server is started with the resolved binary, model,
  mmproj, draft and lora. The shards of a split model must resolve to one directory with their shard names. llama-server runs
  in the binary's real directory, so the backend plugins it finds there are the pinned ones.
- **Digests in `config.json`.** `sha256`, `mmprojSha256`, `draftSha256`, `loraSha256`, `binarySha256` and `librarySha256` are
  the SHA-256 of the files. A split model has a list with one digest per shard, in order. With `binarySha256`, `librarySha256` is
  the whole set of libraries (by file name): one that is not listed, or listed but gone, is refused. `kinherd-node
  up` writes all of them for the models it adds. The node hashes a file with a `config.json` digest at least once
  after each node start.
- **First use.** An entry without digests (written by hand or by an older version) is pinned at its first start:
  the node hashes the files, logs the digests and keeps them in `llm-pins.json` in the node's state directory
  (`~/.local/state/aigw-node/` by default). Later starts compare against them. A library that appears later is
  refused, and so is a `binary` (or `llama-server` on `$PATH`) that now resolves to another file. A digest in
  `config.json` always wins over a first-use pin. The node and `kinherd-node pin` lock `llm-pins.json` while they
  change it.
- **Fast restarts.** The pin file keeps each file's size, modification time, change time, device and inode. A
  first-use pinned file that has not changed is not hashed again; a changed one is.
- **Hung file systems.** Checking the files before a start (the hashing included) has no deadline while it reads, so a
  large model on a slow disk takes as long as it takes; one that reads nothing for 60 s (a hung file system) ends that
  start ("made no progress for 1m0s") instead of keeping the model "loading". The node tries again when it restarts, and
  from version 0.3.8 also at the next resume (after a pause). The node hashes one model's files at a time (they often
  share a disk); waiting for another model does not count, and status shows it ("waiting for <model>'s file check",
  status.json `waiting`). A pause or a node stop ends the check, and a check given up on that finishes later changes
  none of a newer start's files.
- **Before the start.** Right before it starts llama-server, the node compares the files and the scanned
  directories again: a new llama.cpp library or `.metallib` in one of them, or a changed one, stops the start.
  Every directory named in `libggml` that exists is scanned and watched (also an empty one). Directories it
  would scan but that do not exist (`kernels/`, the ggml keg, a directory path named in `libggml`) are watched
  too: if one appears, that is a change.
- **While it runs.** When the model has loaded, and then every two minutes, the node compares the files and
  directories again (symlink targets, size, times, device, inode) and lists what llama-server has mapped
  (`/proc/<pid>/maps` on Linux, `/usr/sbin/lsof` on macOS, before version 0.3.8 `/usr/bin/vmmap`). It stops llama-server
  for a changed file, a mapped llama.cpp library or `.metallib` that is not pinned or was deleted, for a mapped pinned
  path with another inode than the pinned file, and on Linux for a running binary (`/proc/<pid>/exe`) with another inode
  (the device number is not compared: btrfs and overlayfs report other numbers there). These checks run
  beside the server, so pausing and health checks never wait for them.
- **The first check must succeed.** The model counts as loaded only after the first check has passed. If the node cannot
  list the mapped files then (no `lsof`, a timeout, `/proc` not readable), it stops llama-server with an error and tries
  again when it restarts, from version 0.3.8 also at the next resume. A later check that cannot list them adds a warning
  to `kinherd-node status` each time and is a gap like the sandbox check's: with `sandbox` `require` it stops the model
  until the node restarts, otherwise the model serves its owner only until a check lists them again. A running check
  that does not answer within 210 s (twice the 60 s check deadline and a grace of 90 s) is a gap too, flagged when that
  time is up and cleared once it answers. The mapped-file check is best effort: it shows what llama-server loaded, it
  does not contain it.
- **Permissions.** The node refuses a file, or a directory above it (also above the path through its symlinks),
  that belongs to another user than you or root, or that others may write. A root-owned sticky directory such as
  `/tmp` is accepted. The node never changes the permissions of your files itself.
- **Your private group.** Debian 13 and Ubuntu 24.04 give every user a group of their own and a umask of 0002, so
  the files and directories you make are writable by that group. The node accepts group-write when the group is
  the owner's private group: its gid is the owner's primary gid, its name is the owner's name, it has no members,
  and no other account has it as its primary group. This applies to every check below (model, mmproj, draft,
  `llama-server` and its libraries, plugin directories, the directories above them, `sandboxReadPaths`, the state
  directory). The node reads the accounts from `/etc/passwd` and `/etc/group` only. When `/etc/nsswitch.conf`
  names any other source than `files`, `compat` or `systemd` for `passwd`, `group`, `initgroups`,
  `passwd_compat` or `group_compat` (`sss`, `ldap`, `winbind`,
  `nis`, ...), the exception is off and no group counts as private: a directory group could reuse a local
  private group's gid and give its members that gid at login. Group-writable files are then handled as below
  (fail closed). A missing `nsswitch.conf` means files, as glibc assumes. NIS compat entries (`+` lines) in
  the files switch the exception off too. Outside what the node can see, and so outside the rule: a group
  password in `/etc/gshadow` (`newgrp`), a session that kept the gid of a member removed since, and a setgid
  program the owner made; these are actions of the owner or root. On macOS the files' group is `staff`, which
  has members, so nothing changes there.
- **Any other group.** Group-writable is handled by what the file is; the message names the path and the group,
  for example `/srv/models/m.gguf is writable by group staff (gid 20); run: chmod g-w /srv/models/m.gguf`:
  - **Code** (the `llama-server` binary, its libraries, the scanned plugin and backend directories, and the
    directories above them): refused unless `config.json` has `binarySha256` and `librarySha256`, whether or not
    a first-use pin exists. With those digests a group member's swap is still detected, but only when the node
    compares again: before the next start, or after load while llama-server runs, so the swapped code may already
    have run. That is why group-writable code needs the digests in `config.json`. `kinherd-node pin --reset`
    writes them (Homebrew's directories are group-writable).
  - **Model, mmproj and draft**: refused while a pin is taken on first use (a group member could swap the file before
    the first hash), a warning once pinned or with digests in `config.json`.

  Warnings show in the log and in `kinherd-node status` (one per directory). macOS ACLs are not checked. The
  state directory must belong to you and not be writable by others, nor by a group other than your private group.
- **Mismatch.** The node does not start llama-server, shows the error in `kinherd-node status`, and does not
  retry until it restarts. The same goes for a file whose permissions it refuses.
- **After an intended upgrade** (a new quantisation, a llama.cpp upgrade, another `llama-server` on `$PATH`):
  `kinherd-node pin --reset [ID]` (or `kinherd-node pin ID --reset`) hashes the files as they are now, prints the
  old and new digests, and writes them into `config.json` (with a backup) and `llm-pins.json`. Restart the node
  afterwards. `kinherd-node pin` alone shows the pins.
- **Expected refusals.** These are on purpose; each says what to do:
  - after `brew upgrade llama.cpp` (or any new build): the binary or a library changed. Run
    `kinherd-node pin --reset`.
  - two libraries with the same file name in different scanned directories: the node cannot tell which one
    llama-server loads. Remove one.
  - with `binarySha256` in `config.json`, every library the node finds must be in `librarySha256`, and every
    entry there must exist. Run `kinherd-node pin --reset` after adding or removing a backend.
  - group-writable code without digests in `config.json`, or a group-writable model being pinned on first use,
    when the group is not your private group: `chmod g-w` the path the message names, or run
    `kinherd-node pin --reset` (it writes the digests into `config.json`).
- **Status.** `kinherd-node status` says *pinned (config.json)*, *pinned on first use* or *unpinned* (no digests
  and no state directory), with any permission warnings. `kinherd-node gates -llm <id>` checks the pins again without
  taking new ones (start the node first, or set the digests) and puts the digests in its proof record.
- **Limits.** The node hashes a file and then starts llama-server, which opens it: a swap in that short window is
  caught only by the next comparison. A `url` model is a server you run yourself: nothing is pinned.

### llama-server's environment

- **Environment.** llama-server gets only `PATH`, `HOME`, `USER`, `LOGNAME`, `LANG`, `LC_*`, `TMPDIR`, `TZ` and the
  GPU device variables (`CUDA_VISIBLE_DEVICES`, `CUDA_DEVICE_ORDER`, `HIP_VISIBLE_DEVICES`, `ROCR_VISIBLE_DEVICES`,
  `GPU_DEVICE_ORDINAL`, `HSA_OVERRIDE_GFX_VERSION`, `ONEAPI_DEVICE_SELECTOR`, `ZE_AFFINITY_MASK`,
  `GGML_VK_VISIBLE_DEVICES`, `GGML_CUDA_DEVICES`, `GGML_METAL_DEVICES`, `GGML_OPENCL_DEVICE`). `LLAMA_*`,
  `LD_*`, `DYLD_*` and other `GGML_*` variables never reach it: they set options like flags or load other code.
- **`env`.** An llm entry may add only these exact pairs: `GGML_METAL_PQ2_COEF=1`, `LLAMA_MTP_PREFILL_LEAN=1` and
  `GGML_METAL_SSM_CONV_ROWS=1` (the PrismML llama.cpp fork's Metal kernels for its PQ2_0 type and its lean MTP
  prefill). Any other key, or another value, is refused when the config is loaded, and so is `env` without a
  pinned `binary` and `binarySha256`: the pairs switch on code paths of one particular build. The pairs go into
  llama-server's environment after the filtered one (and into the systemd unit's environment file); the node's own
  environment never supplies them. They are part of the launch hash ([RECIPES.md](/docs/reference/recipes/#chat-recipe-gates))
  and shown in the status and proof records.
  The node adds `VK_LOADER_LAYERS_DISABLE=~implicit~` (no implicit Vulkan layers), `XDG_DATA_DIRS=/usr/share`,
  `XDG_DATA_HOME` in an empty directory of its own, and `CUDA_CACHE_DISABLE=1`: no CUDA kernel cache that
  something else could change. On a GPU whose kernels the build only has as PTX, CUDA then compiles them again at
  each start, which can take a while.
- **Prompt cache.** llama-server keeps earlier conversations in memory, by default up to 8192 MB. From version 0.3.8 the
  node sets `LLAMA_ARG_CACHE_RAM=1024` (MB), enough for one long conversation; `--cache-ram` in `args` wins. It is not
  part of the launch hash, nor of `memoryMB`; the default memory cap counts it ([Sandbox](#sandbox)). Before, the node
  set no limit.
- **Config files.** Recent llama-server reads `/etc/llama.cpp/config.ini` and `$XDG_CONFIG_HOME/llama.cpp/config.ini`
  before its command line. The node points `XDG_CONFIG_HOME` at an empty directory of its own, and refuses to start
  llama-server while `/etc/llama.cpp/config.ini` exists.
- **Web UI and API key.** The node always passes `--no-webui` and gives each start a new random API key
  (`LLAMA_API_KEY`), which it sends with every request. While llama-server runs the key is also in `llm-<id>.key`
  in the state directory (0600); the node removes it when llama-server stops. `kinherd-node gates -llm <id>` uses
  that key for the node's own llama-server (never `$OPENAI_API_KEY`); `-key-file` is for other servers. This
  needs a llama.cpp build with `--no-webui`. Without a state directory the node uses a temporary directory and
  removes it when llama-server stops.

### Sandbox

The pins detect a swapped file. The sandbox limits what llama-server can do if it is compromised anyway (a GGUF
file that exploits a parser bug, a backdoored build that matches its pin): it should not read your files, write
outside its own directories, run other programs or reach the network.

- **Setting.** `sandbox` per chat model: `auto` (default) uses the best sandbox that works on the machine; what it
  could not apply is listed in `kinherd-node status`. A model serves **only its owner** (jobs of other owners,
  or of an unknown owner, are refused; `kinherd-node status` says so on a `WARNING:` line of its own, and the log
  says so) while its llama-server runs without a sandbox, shares the host's network namespace (Linux without unix
  socket support), has a sandbox the check found a gap in, or (Linux) has not been checked yet. The chat model
  decides this for each request once the request holds a slot, for the llama-server running then; a request
  admitted for one llama-server is never sent to the next one. The node announces chat models from `config.json`
  to the hub as local, without a package digest, so the hub offers them to their owner only. It does the same with
  the model of a [chat package](#a-chat-model-from-a-package) while that serves only its owner. `require` refuses to start llama-server unless the sandbox was checked on the running
  process and the check found no gap (below). On Linux `require` also refuses a llama-server without unix socket
  support (it would keep the host network), bubblewrap without a system call filter or older than 0.8 (it cannot
  forbid user namespaces), and a sandbox without a memory cap of its own (no systemd user manager). The error is
  in `kinherd-node status`, and the node does not retry until it restarts. `off` never sandboxes.
- **Unix socket.** When llama-server can listen on a unix socket (the help text `UNIX socket` is in the bytes of its
  binary or, from version 0.3.8, of a pinned `libllama*` library it links, as in the llama.cpp builds that take
  `--host PATH.sock`), the node
  starts it with `--host <state>/llama-run-<id>/llama.sock` (a short temporary `kn-llm-*` directory when that path is
  too long for a socket) and talks to it there. llama-server then needs no network at all, and the sandboxes below give
  it none. The node dials the socket only once it knows llama-server's process, only when it is a socket of yours (not a
  symlink: llama-server can write that directory), through the directory as the node opened it (Linux), and only talks
  to it when the process at the other end is llama-server's own. An older build listens on `127.0.0.1:<port>` as before
  (see *Limits*). `kinherd-node status` shows the socket as the model's address (`unix:/…/llama.sock`);
  `kinherd-node gates -llm <id>` finds it (and, like the node, talks to it only when the process at the other end is the
  one status.json names, `enginePID`), and `-url unix:/…/llama.sock` names one.
- **The root (Linux).** llama-server's root file system is empty and read-only; only an allow-list is bound into it:
  `/usr` (all of it, except `/usr/local`, which is an empty read-only directory: what no package manages, and
  the sockets of such software) and the merged `/bin`, `/sbin`, `/lib*` (as their symlinks, or bound
  when they are directories), a few files of `/etc` (`ld.so.cache`, `ld.so.conf*`, `localtime`, `alternatives`,
  and the GPU registries `OpenCL`, `vulkan`, `glvnd`, `egl`, `nvidia` when present), the files the loader opens
  for the pinned binary and libraries outside `/usr` and `/lib*` or in `/usr/local` (each linked library as the
  loader finds it and its real file, and the ELF interpreter), one by one: their directory comes whole only when
  it holds nothing but llama.cpp's files and is not in or above your home or the node's directories. So a CUDA
  tree in `/usr/local/cuda` or a ROCm tree in `/opt` shows only the libraries llama.cpp links; what a runtime
  loads more with `dlopen` (Vulkan ICDs, `cuda/compat`, plugins) needs `sandboxReadPaths`, which may also name
  paths in `/usr/local` (a path with another file system mounted inside it is refused). Also `/sys` (read-only), `/proc`, a minimal `/dev`, an empty read-only `/tmp` and `/run`,
  and the paths below. Nothing else of the host: no
  `/home`, `/root`, `/var`, `/run`, `/srv`, `/mnt`, `/media`, `/nix`, `/opt` (other than the loader's directories),
  and no other `/etc` file. A GPU runtime that loads files from elsewhere (a driver plugin, an ICD the registry
  points outside these paths) needs `sandboxReadPaths`: absolute real paths (no symlink on the way), not in or
  above `/dev`, `/run`, `/tmp`, `/proc`, `/sys`, `/home`, `/root`, your home or the node's directories, and
  passing the same permission check as pinned files; shown read-only.
- **What llama-server sees.** Read-only: the pinned files (model shards, mmproj, draft, lora, binary, libraries), the
  node's start helper (Linux), and the library and plugin directories (and the binary's directory) only when they
  are outside the home directories (`/home`, `/root`, `/Users`, your home) and the node's directories and hold
  nothing but llama.cpp's files: regular files with llama.cpp's names, symlinks to such files in the same
  directory, and a `kernels/` directory of `.metal` files. When such a directory later gets anything else, the
  node restarts llama-server, which then sees only the pinned files there. A binary in a directory with other
  files (`~/bin`, `~/.local/bin`, `/usr/bin`), or a llama.cpp built in a home directory (such as a fork's
  `~/src/llama.cpp/build/bin`), brings only its pinned files; on macOS ggml may still list the names
  in that directory. Not the other files next to the model. Writable: only its own empty `llama-config-<id>`,
  `llama-data-<id>` and `llama-run-<id>` directories in the state directory. On Linux the node's own config, data
  and state directories are hidden too, also when they are outside the home directory (`AIGW_NODE_HOME`,
  `/var/lib/…`).
- **The start helper (Linux).** llama-server starts through `kinherd-node llm-exec -- llama-server …` inside the
  sandbox. The helper sets llama-server's OOM score to 1000 (the kernel kills it first, never the node) and, when
  the kernel has Landlock, limits `execve` to llama-server and its ELF loader: no shell or `/usr/bin` program can be
  started directly. Programs can still be loaded through the loader (`ld.so FILE`), from `memfd_create` or with
  `execveat` on an open file; Landlock does not stop that. Then it executes llama-server (the same process). It
  says on stderr what it applied; the status shows it. Without Landlock (older kernels, or a kernel built without it) the status lists
  the exec allow-list as not applied; `require` does not refuse that alone. With bubblewrap and without a sandbox it also
  asks the kernel to kill llama-server when its parent dies (`--die-with-parent`), because Ubuntu's AppArmor profile for
  bubblewrap drops an earlier request.
- **Linux: systemd.** When a systemd user manager of systemd 257 or later answers (`systemctl --user`),
  llama-server runs as the transient user service `kinherd-llm-<id>.service` (`systemd-run --user --pipe
  --wait`), with `PrivateUsers=yes`, `PrivatePIDs=yes` (its own process namespace and `/proc`: it cannot see or
  reach the node's processes), the root above (`TemporaryFileSystem=/:ro`, `MountAPIVFS=yes`,
  `BindReadOnlyPaths=` for the allow-list, `BindLogSockets=no`: not even the journal's sockets),
  `PrivateDevices=yes` with only the GPU render and compute nodes bound in (`/dev/dri/renderD*`, `/dev/kfd`,
  `/dev/nvidia*`, not the display nodes `card*`, `nvidia-modeset`, `nvidia-uvm-tools` or `/dev/nvidia-caps`
  (MIG configuration and monitoring: MIG instances do not work in the sandbox);
  `DeviceAllow=` for each; none for a CPU-only model) and an empty `/dev/pts` (systemd binds
  the host's terminals there otherwise), a private `noexec` `/dev/shm` and `/dev/mqueue`, `BindReadOnlyPaths=` for the pinned paths,
  `BindPaths=` for its own directories, `NoExecPaths=` on them, an empty read-only `/tmp` and `/run`, `NoNewPrivileges=yes`,
  `PrivateNetwork=yes` with `RestrictAddressFamilies=AF_UNIX` (unix socket), `SystemCallFilter=@system-service`
  without `io_uring_*`, `process_vm_readv`/`writev`, `process_madvise`, keyrings, `kcmp` and `pidfd_getfd` (and
  `memfd_create` for a CPU-only model), with Landlock's calls for the start helper (refused calls fail with
  `EPERM`), `SystemCallArchitectures=native`, `LockPersonality=yes`,
  `RestrictNamespaces=yes`, `RestrictRealtime=yes`, `RestrictSUIDSGID=yes`, `ProtectKernelTunables=`,
  `ProtectKernelModules=`, `ProtectKernelLogs=`, `ProtectControlGroups=`, `ProtectClock=`, `ProtectHostname=`,
  `ProtectProc=invisible`, `PrivateIPC=yes`, `KeyringMode=private`, `UMask=0077`, nice 19, `SCHED_IDLE`, the idle
  I/O class, `OOMScoreAdjust=1000`, weights 1, `TasksMax=512` and its own memory cap. `MemoryDenyWriteExecute=yes`
  is set only for CPU-only models (`gpuLayers` 0): GPU drivers may generate code. Its environment is the node's
  allowlist ([llama-server's environment](#llama-servers-environment)), written to a 0600 file in the state
  directory; the variables of the user manager's own environment are unset. From version 0.3.8 the service is bound
  (`BindsTo=`) to the scope `kinherd-llm-<id>.scope`, in which `systemd-run` waits for it. `systemd-run` ends with the
  node, and llama-server then ends with the scope. Before each start the node starts `/usr/bin/true` with the same
  properties; when that fails it tries bubblewrap. An older systemd is not used for the sandbox: without `PrivatePIDs=`
  the engine would see the node's processes and could reach the host through `/proc/<pid>/root`.
- **Linux: bubblewrap.** Otherwise, with a root-owned `/usr/bin/bwrap`: new user, PID, IPC, UTS and cgroup
  namespaces, llama-server as the first process of its PID namespace, a new network namespace with the unix
  socket, no new user namespaces inside (`--disable-userns`, bubblewrap 0.8 or later), the node's system call
  filter (`--seccomp`: `EPERM` for `ptrace`, `process_vm_*`, `process_madvise`, mounts, `unshare`/`setns`,
  keyrings, `bpf`, `perf_event_open`, module and kexec calls, `io_uring_*`, `userfaultfd`, `kcmp`, `pidfd_getfd`,
  `personality` and similar, `memfd_create` for a CPU-only model; `clone` with a `CLONE_NEW*` flag fails with
  `EPERM` and `clone3` with `ENOSYS`; `socket` only for `AF_UNIX`, plus `AF_INET`/`AF_INET6` for a TCP
  llama-server, and `socketpair` only for `AF_UNIX`; other architectures are killed), the root above (bwrap's
  empty root with the allow-list bound into it, made read-only once its own directories are bound), a
  minimal `/dev` (private `/dev/shm` and `/dev/pts`) with the GPU render and compute nodes, the pinned paths read-only, its own directories
  writable, no capabilities, `--die-with-parent`. Its writable directories are not `noexec` (bubblewrap cannot do
  that; only Landlock stops programs written there). With a user manager (an older systemd) it runs in the
  transient scope `kinherd-llm-<id>.scope` with its own memory cap and `TasksMax=512`; without one it stays in the
  node's cgroup, with a warning (and `require` refuses).
- **macOS: sandbox-exec.** llama-server runs under `/usr/bin/sandbox-exec -f <state>/llm-<id>.sb`, a generated
  Seatbelt profile: everything denied except what Apple's `system.sb` allows every process (system frameworks and
  libraries, the dyld cache, basic system services), minus its blanket XPC service lookups and the certificate
  (`trustd`), analytics, notification, user and group directory (`opendirectoryd`) and background activity
  services, reading and mapping the pinned paths, their llama.cpp-only
  directories and Homebrew's `Cellar`, `opt` and `lib` directories (not its `var` or `etc`), writing its own
  directories, the Metal device (`AGXDeviceUserClient`, `IOSurfaceRootUserClient`, the Metal compiler service), and
  listening on its unix socket (or on its localhost port). No outbound network (also not to localhost), no new
  processes, no access to your preferences. Before each start the node runs `/usr/bin/true` under the same
  profile, so a Mac where it does not apply (inside another sandbox) falls back as `auto` says. Metal works; its
  shader cache in your user cache directory is not reachable, so Metal compiles llama.cpp's shaders at each start
  (several seconds). Apple calls `sandbox-exec` deprecated; when it is missing, `auto` runs llama-server
  unsandboxed with a warning.
- **Checked on the running process (Linux).** Right after the start, and before the model counts as loaded, the node
  compares llama-server's namespaces (`/proc/<pid>/ns/{user,mnt,pid,net,ipc,uts}`) with its own, reads its flags
  (`NoNewPrivs` 1, `Seccomp` 2, `CapEff` 0) and its root mount (read-only), checks that its `/dev` holds only the API
  devices and the GPU nodes (no sound, video, `hidraw`, input or terminal devices; checked with a terminal open), that
  its `/dev/shm` and `/dev/mqueue` are not the host's, that its root has no top-level entry outside the allow-list, that
  no socket the node's `/proc/net/unix` lists (by its name as bound and as that name resolves now) exists in its mount
  namespace, that no socket file is in the parts of its root no distribution package fills (the root's directories
  outside `/usr` and `/lib*`: `sandboxReadPaths` and the llama.cpp directories; a walk of at most 8 levels and 20000
  entries: one that cannot finish fails the check), that the bound loader files are there and `/usr/local` holds nothing
  else, and that the node's key, pin, env, config and identity files, entries of your home directory and of every hidden
  directory, `/run/user/<uid>` and `/run`'s system sockets do not exist in its mount namespace. The status lists what
  was confirmed as *(checked)*; what is only configured is *(set)*. Sockets of the host bound by a relative name cannot
  be checked: they are listed, not counted as a gap (any local user could make one). Each check has a deadline (60 s; a
  hung file system): not finishing is a gap, and only one check per model runs at a time, also across restarts of
  llama-server (one still pending is a gap too). Under `require` such a gap stops the model until the node restarts,
  like any other; under `auto` the model serves its owner only and keeps running (no restart). Planning a start (the
  paths, the `sandboxReadPaths` checks) has a deadline too (60 s): a hung mount ends that start, which is tried again
  when the node restarts and, from version 0.3.8, at the next resume; a node stop or pause never waits for it. The node
  refuses to start llama-server when one of its own directories (config, data, state) is inside `/usr` or inside a path
  the root shows. Another owner whose request is refused gets a generic answer; the reason stays in the log and the
  status. With `require` every gap the check finds stops llama-server; with `auto` a gap makes the model serve only its
  owner. macOS has no such check: `sandbox-exec` starts llama-server only after the kernel took the profile.
- **Memory.** The node's service and each llama-server have separate caps: the service `nodeMemoryMaxMB` (for a node
  with chat models; when it is not set, max(512, `memoryLimitMB` + 256) when models run inside the node (packages in its
  `models/` directory), else 512, with `MemoryLow=` at half of it so the node's memory is reclaimed last), each
  llama-server `memoryMaxMB` in its unit or scope (default: min(6144, the machine's memory - the node's cap - 1024 MB),
  at least 512; when the entry sets `memoryMB`, at least that plus, from version 0.3.8, 1024 MB for the prompt cache
  plus the larger of 1024 MB and a quarter of both, so `MemoryHigh` stays above what the model needs, never above the
  machine's memory; both values at most 16 TiB). Together a node may use their sum: on a 16 GB machine 1280 + 6144 MB
  for one chat model on a node that also runs packaged models (`memoryLimitMB` 1024), 512 + 6144 MB on one that does
  not; a 13000 MB model (`memoryMB` 13000) gets 17530 MB (16250 before version 0.3.8), so the node and that engine
  together may use 512 + 17530 MB. The cap also charges the model's mapped page cache: a cap below the model's size
  means heavy paging. Set `memoryMaxMB` to choose the cap yourself (it always wins). Without a user manager (bubblewrap
  or no sandbox in a container) llama-server stays in the node's cgroup, with a warning. macOS has no memory cap.
- **Lifetime** (from version 0.3.8). Only the node stops llama-server. `systemctl --user stop` and `restart`, and Ctrl-C
  when the node runs by hand, reach only the node: it lets running answers finish (20 s at most; a second Ctrl-C ends
  the wait), stops llama-server and ends. When the node is killed, llama-server ends too, within 10 s. On a Mac the wait
  is 3 s, Ctrl-C also reaches llama-server and still cuts the answer, and a node run by hand that is killed leaves
  llama-server running until its next start. Before, stopping the service on Linux could cut a running answer.
- **Leftovers.** On Linux llama-server has normally ended with the node already. A llama-server that no unit or scope
  holds (macOS, bubblewrap or no sandbox without a user
  manager) is recorded in `llm-<id>.run` with its pid, binary and start time (and boot id on Linux). After a node
  was killed, the next start stops it only when the recorded binary is the llama-server this start runs (as pinned)
  and that process still runs it with the recorded start time. When the recorded process still runs but this
  start runs another llama-server (an upgrade), the node leaves it alone, keeps the record (as `llm-<id>.kept.run`,
  so the next record does not replace it) and shows a warning in `kinherd-node status` while that process runs. Units and scopes are stopped by their own names. The node never stops a process by its
  name.
- **How to check.** `kinherd-node status` shows, under each chat model, `sandbox: <kind>, unix socket (mode …,
  checked on the running process)`, an `active:` line and a `not applied:` line for each protection that is not
  in place, with the reason. On Linux with systemd: `systemctl --user status kinherd-llm-<id>` and
  `systemd-analyze --user security kinherd-llm-<id>.service`. `kinherd-node gates -llm <id>` puts the kind, whether
  it was checked and the gaps in its proof record (`sandbox`, `sandboxChecked`, `sandboxMissing`).
- **Limits.** Be clear about what this does not do:
  - On Linux all of `/usr` (except `/usr/local`) and `/sys` are readable: installed software and kernel
    information, not your files. On macOS everything that is not allowed above is denied.
  - The socket check is as good as its two sources: the node's `/proc/net/unix` (the host's network namespace),
    and the walk of the root's non-distribution parts. A socket another network namespace made inside `/usr`,
    or one root bound elsewhere and then renamed into `/usr` (`/proc/net/unix` keeps the old name), is in
    neither; both need root. systemd's `RestrictAddressFamilies=` does not
    filter `socketpair` (which only makes unix socket pairs anyway).
  - The GPU nodes stay reachable, and GPU drivers are a large attack surface: a kernel or driver exploit is not
    contained.
  - Landlock limits `execve`, not code llama-server maps into memory itself; its ELF loader (`ld.so`) must stay
    executable (the kernel loads it for llama-server), so a program can still be loaded through `ld.so`, from a
    `memfd` or with `execveat`. Without Landlock, Linux llama-server can run the programs installed on the system
    (inside the same sandbox); with bubblewrap also programs it writes into its own directories, which bubblewrap
    cannot mount `noexec`.
  - Without unix socket support, on Linux the network stays open (`require` refuses this): `IPAddressDeny=`
    needs cgroup BPF, which a systemd user manager cannot attach (it is silently not applied, so the node does
    not set it), and a network namespace would cut the node off from llama-server's port. macOS still allows
    only the localhost port.
  - A user manager cannot drop the capability bounding set (the check confirms llama-server has no capabilities).
    On distributions that restrict unprivileged user namespaces (Ubuntu 24.04's AppArmor setting
    `kernel.apparmor_restrict_unprivileged_userns`), the systemd properties or bubblewrap may not apply: the start
    probe then fails, the node falls back, and the status says so. Ubuntu 26.04 comes with a profile that lets
    bubblewrap work, so llama-server runs in bubblewrap there.
  - The macOS profile is the only containment there; the Mach services that `system.sb` allows every process
    stay reachable, except those named above.
  - A compromised llama-server still decides the answers it returns, and can use the CPU, GPU and memory it is
    given.
  - Tested: macOS on Apple Silicon with Metal (sandbox-exec), a systemd 257 user manager, and bubblewrap 0.9, on a
    kernel without Landlock. The CI workflow starts it with a stand-in for llama-server, and with Landlock where the
    kernel has it: on Ubuntu 26.04 as a systemd service, on Ubuntu 26.04 with its AppArmor setting in bubblewrap, and on
    Ubuntu 24.04 (systemd 255, that setting off) in bubblewrap. `node-linux-llm.yml`, which is started by hand, does the
    first and the last with a real llama-server and a tiny model. GPU drivers on Linux, and Ubuntu 24.04 with its
    AppArmor setting on, were not tested.

### Extra arguments

`args` may only tune performance, memory, sampling defaults and the chat format. The node refuses any other flag at
start-up and names it in the error. `config.json` may use `--flag value`, `--flag=value` and the short forms; the
node passes `--flag=value` to llama-server as two arguments, because llama-server does not split it. A value may
not look like a flag (except a negative number). Flags differ between llama.cpp versions: a flag your build does
not know makes llama-server stop with an error, shown in `kinherd-node status`.

Allowed:

| Group | Flags |
|---|---|
| CPU | `-t` `--threads`, `-tb` `--threads-batch`, `--threads-http`, `-C` `--cpu-mask`, `-Cr` `--cpu-range`, `--cpu-strict`, `--prio`, `--poll`, `-Cb` `--cpu-mask-batch`, `-Crb` `--cpu-range-batch`, `--cpu-strict-batch`, `--prio-batch`, `--poll-batch`, `--numa` |
| Context and batching | `-c` `--ctx-size`, `-b` `--batch-size`, `-ub` `--ubatch-size`, `--keep`, `-n` `--predict` `--n-predict`, `-cb` `--cont-batching`, `-nocb` `--no-cont-batching`, `--cache-reuse`, `-cram` `--cache-ram`, `-ctxcp` `--ctx-checkpoints` `--swa-checkpoints`, `--swa-full`, `--context-shift`, `--no-context-shift`, `-sps` `--slot-prompt-similarity`, `-dt` `--defrag-thold`, `--warmup`, `--no-warmup`, `--kv-unified-per-slot` |
| GPU and memory | `-ngl` `--gpu-layers` `--n-gpu-layers`, `-sm` `--split-mode`, `-ts` `--tensor-split`, `-mg` `--main-gpu`, `-dev` `--device`, `-fa` `--flash-attn` (`on`, `off` or `auto`), `-ctk` `--cache-type-k`, `-ctv` `--cache-type-v`, `-nkvo` `--no-kv-offload`, `-kvo` `--kv-offload`, `-kvu` `--kv-unified`, `-no-kvu` `--no-kv-unified`, `-lm` `--load-mode` (`auto`, `none`, `mmap`, `mlock`, `mmap+mlock`, `dio`), `--mlock`, `--mmap`, `--no-mmap` (older builds), `-lzm` `--lazy-mode` (`on`, `off`, `auto`), `-nr` `--no-repack`, `--repack`, `--no-host`, `--no-op-offload`, `--op-offload`, `-ot` `--override-tensor`, `-cmoe` `--cpu-moe`, `-ncmoe` `--n-cpu-moe`, `-ncffn` `--n-cpu-ffn`, `-fit` `--fit` (`on` or `off`), `-fitt` `--fit-target`, `-fitc` `--fit-ctx`, `--check-tensors`, `--mmproj-offload`, `--no-mmproj-offload`, `--image-min-tokens`, `--image-max-tokens` |
| RoPE / YaRN | `--rope-scaling`, `--rope-scale`, `--rope-freq-base`, `--rope-freq-scale`, `--yarn-orig-ctx`, `--yarn-ext-factor`, `--yarn-attn-factor`, `--yarn-beta-slow`, `--yarn-beta-fast` |
| Chat format | `--jinja`, `--no-jinja` (not with `tools`), `--chat-template NAME` (a built-in name only, such as `chatml`), `--chat-template-kwargs`, `--reasoning-format`, `--reasoning-budget`, `-rea` `--reasoning` (`on`, `off` or `auto`), `--reasoning-effort`, `--prefill-assistant`, `--no-prefill-assistant` |
| Sampling defaults | `-s` `--seed`, `--temp` `--temperature`, `--top-k`, `--top-p`, `--min-p`, `--top-nsigma` `--top-n-sigma`, `--typical` `--typical-p`, `--xtc-probability`, `--xtc-threshold`, `--repeat-last-n`, `--repeat-penalty`, `--presence-penalty`, `--frequency-penalty`, `--dry-multiplier`, `--dry-base`, `--dry-allowed-length`, `--dry-penalty-last-n`, `--dry-sequence-breaker`, `--dynatemp-range`, `--dynatemp-exp`, `--mirostat`, `--mirostat-lr`, `--mirostat-ent`, `--samplers`, `--sampling-seq` `--sampler-seq`, `--ignore-eos`, `-l` `--logit-bias` |
| Speculative decoding | `--spec-type` (`none`, `ngram-mod` or `draft-mtp` only), `--spec-ngram-mod-n-min`, `--spec-ngram-mod-n-max`, `--spec-ngram-mod-n-match` (integers 1-1024), `--spec-draft-n-min` (0-64), `--spec-draft-n-max` (1-64), `--spec-draft-p-min` `--draft-p-min` (0-1), `-ngld` `--gpu-layers-draft` `--n-gpu-layers-draft` `--spec-draft-ngl` (0-1000, `auto` or `all`) |

Everything else is refused. In particular: downloads (`-hf`, `--hf-repo`, `--hf-file`, `--hf-token`, `-mu`
`--model-url`, `--mmproj-url`), network (`--rpc`, `--host`, `--port`, `--path`, `--api-prefix`, `--api-key*`,
`--ssl-*`), other weights (`-m` `--model`, `--mmproj`, `--lora*` (an adapter comes from the `lora` key), `--control-vector*`, `-md` `--model-draft`
`--spec-draft-model`, `-hfd` `--hf-repo-draft` and the other draft options; a draft comes from the `draft` key), files (`--slot-save-path`, `--log-file`, `--chat-template-file`, `--grammar-file`,
`--json-schema-file`, lookup caches), and server features (the web UI, `--props`, `--metrics`, `--slots`, tools and
MCP, embeddings, the models router). The flags the node sets itself (`--model`, `--mmproj`, `--host`, `--port`,
`--alias`, `--parallel`, `--api-key`, `--no-webui`, `-md`, `--lora-scaled`) are refused too; use the matching `config.json` keys.

### LoRA adapters

- **One pinned adapter per model.** `lora` names one `.gguf` LoRA adapter file (llama.cpp's format, not a split
  GGUF; an MLX or PEFT adapter must be converted first). It is pinned like the `draft`: `loraSha256`, first use,
  `pin --reset`, and a mismatch refuses the start. It is resolved and passed by the node as
  `--lora-scaled <path>:<loraScale>`, shown read-only in the sandbox, watched by the running and mapped-file
  checks, and recorded in status (`pins.lora`) and proof records (`loraSha256`).
- **Only from config.json or a chat package.** Every adapter flag in `args` is refused (`--lora`, `--lora-scaled`,
  `--lora-init-without-apply`, `--control-vector*`). Requests cannot choose or change an adapter: llama-server's
  `lora` request field is not passed on, and the node never calls `/lora-adapters`.
- **Paths.** llama-server reads the value as a list `FNAME:SCALE,...`, so a `lora` path (also after its symlinks are
  resolved) with `,` or `:` in it, or with a space at either end, is refused.
- **Scale.** `loraScale` is 0.01 to 2 (unset: 1). The adapter's file name and scale are part of
  `launchSha256`, so a proof for the base model never covers the adapted launch: gate the adapted model on its
  own. An adapter is tuned for one base file; another quantisation of the same model can need a lower scale.
- Needs a llama.cpp whose `--lora-scaled` takes `FNAME:SCALE` (checked: upstream v1.1.0 and the PrismML fork `prism-b12178-03ec600`); older builds
  take two values and fail to start, which the start check reports.

### A chat model from a package

A [chat package](/docs/reference/model-package/#chat-packages) is installed like every other package and runs in a llama-server of its
own, on Linux and on a Mac. Only such a model can serve other owners, because its publisher signed what it is. It needs no
entry in `config.json`. How to get there from a model file, step by step:
[Share a chat model from a computer](/docs/reference/recipes/#share-a-chat-model-from-a-computer).

- **Program.** The llama-server is the one of the first `llm` entry in `config.json` that has a `binary`, with that
  entry's `binarySha256`, `librarySha256`, `runtime`, `sandbox`, `sandboxReadPaths` and `keepLoadedWhenPaused`. Without
  such an entry it is the `llama-server` on `$PATH` or in one of the places where `kinherd-node up` looks. Without any,
  the package stays installed, `kinherd-node status` says what to install, and the hub does not hear of the model.
- **Pins.** The model and its adapter must have the SHA-256 in the signed manifest. `kinherd-node pin --reset` never
  changes that. A llama-server without a `binarySha256` is pinned at its first start, in `llm-package-pins.json`. After an
  upgrade of llama.cpp run `kinherd-node pin --reset <id>` and restart the node: with the id of the package, or, when the
  llama-server comes from an entry in `config.json` with a `binarySha256`, with the id of that entry.
- **Settings.** `contextSize`, `threads`, `batch`, `kvType`, `maxTokens`, `lora`, `loraScale` and `memoryMB` come from the
  manifest. Without `threads` and `batch` llama.cpp decides. `cpuMask`, `gpuLayers`, `mtp` and `mtpDraft` are for phones:
  the node does not use them and its log says so. Tool calls are on.
- **Same id.** A package wins over the entry in `config.json` with the same id.
- **Memory.** Before each start the node compares `memoryMB` plus 256 MB with the memory that is free. The `memoryMB` of
  other chat models that run or start does not count as free. If it does not fit, the error names both numbers and the node
  tries again after at most a minute. A model from `config.json` is not checked and goes first: a package's model that does
  not fit beside it waits. An entry that is paused, or whose llama-server failed to start or has just stopped by itself, does
  not count, so when it starts later, both can run. When two packages start together and only one fits, either of them can be the one that runs.
- **Requests of other owners.** One answer has at most 400 tokens, including what the model thinks before it answers. `n`,
  `logprobs` and `top_logprobs` are dropped and nothing is taken from the prompt cache. Such a request never waits: while
  the model is busy it gets 429. So you wait for at most one answer of another owner. Its prompt may fill `contextSize`, and
  reading a long one takes time too: the hub ends a request after `openai.chatTimeoutSec` (300 s). Your own requests keep the
  package's `maxTokens`.
- **Trust.** When the signer's key is removed, the package is revoked or replaced, or its file changes, the node stops
  llama-server. A running answer ends with an error. While the node runs, it looks for a changed file every 2 minutes.

### Speculative decoding

- **Types.** `--spec-type` takes one of three values, once (llama-server combines repeats into a list); any other (`ngram-cache`, `draft-simple`, `draft-eagle3`,
  `draft-dflash`, `draft-dspark`, the other `ngram-*` types, a comma list) is refused when the config is loaded:
  - `ngram-mod` drafts from the text already in the context: no other weights, and lossless (greedy outputs are
    the same as without it). The usual choice.
  - `draft-mtp` uses a multi-token-prediction head: inside the model file (models published with an MTP head), or
    a separate draft file set with `draft`. It can be much faster, but on some backends (Metal with Gemma 4) the
    output under greedy decoding is not bit-exact, so it is an opt-in per recipe with its own gate proof.
  - `none` (the default) is plain decoding.
- **`draft`.** A separate drafter `.gguf` is pinned like the `mmproj` (`draftSha256`, first use, `pin --reset`, a
  mismatch refuses the start; one file, not a split GGUF), resolved and passed by the node as `-md <path>` (with `gpuLayers` also `--gpu-layers-draft <gpuLayers>`, unless
  `args` have `-ngld` or another spelling of it), shown read-only in the sandbox,
  watched by the running and mapped-file checks, and recorded in status (`pins.draft`) and proof records
  (`draftSha256`). It needs `--spec-type draft-mtp` in `args`; other draft types are refused, since llama.cpp would
  run the file as a full draft model.
- **Visible.** The type is in `kinherd-node status` and status.json (`specType`) and in every proof record, so a
  launch that is not bit-exact can be told apart.
- Flag names were checked against llama.cpp `llama-server --help` (PrismML fork `prism-b12178-03ec600`, based on
  upstream b12178). Older builds that lack a flag stop with an error.

## 3. What the node does

- **Start.** When the node serves (the guest policy allows it), it runs
  `llama-server --model … --host <state>/llama-run-<id>/llama.sock --alias <id> --ctx-size … --parallel …` in its
  sandbox ([Sandbox](#sandbox); `--host 127.0.0.1 --port <free>` for a build without unix sockets), polls `/health`
  until it answers 200 (503 while the model loads), then advertises the model to the hub (a heartbeat within
  `policy.checkSeconds`).
- **Health and restarts.** `/health` is checked every 15 s; three failures in a row, or the process exiting, stop it
  and start it again with backoff (1 s, 2 s, … 60 s; reset after 10 minutes of uptime); a package's model waits between half
  of that and all of it. The last lines of its output
  are in the error shown by `kinherd-node status`; a missing binary says so. The node starts and stops no `url` server: when
  the connection to its address fails in two checks in a row (being slow is no failure), its running requests end with 503.
- **Requests.** The hub sends the client's OpenAI request; the node passes it to `llama-server`'s
  `/v1/chat/completions` (the model name replaced by the alias) and relays the answer, or for a stream every chunk
  as it arrives (with `stream_options.include_usage`, so the final usage reaches the hub). Only documented OpenAI
  fields are passed on (`messages`, `max_tokens`, `temperature`, `top_p`, `stop`, `seed`, `presence_penalty`,
  `frequency_penalty`, `logit_bias`, `logprobs`, `top_logprobs`, `response_format`, `tools`, `tool_choice`,
  `parallel_tool_calls`, `user`, `n`), plus one chat template variable: `chat_template_kwargs.enable_thinking`
  (a JSON boolean; every other template variable is dropped), so a client can switch a model's thinking on or off
  per request, also under a launch with `--reasoning off` (checked with llama.cpp v1.1.0); llama.cpp extensions
  such as `id_slot`, `grammar`, `n_probs` or `cache_prompt` are dropped, and `max_tokens` is capped at
  `maxTokens`. Images are inline data URLs; a model without `mmproj`/`vision` refuses them with 400. A hub `cancel` (the client went away) aborts the upstream
  request, which stops the generation, and the node still answers with the tokens streamed so far. Errors reach
  clients as generic messages (`model … is not available right now`, `inference failed`); llama-server's output stays
  in the node's log and `kinherd-node status`. What it prints while it serves can quote a chat, so the node keeps each
  such message only up to the colon before its details, without the lines that follow. The log names a failed request
  by its status only.
- **Speed in the log.** From version 0.3.8 the node logs `msg="chat answered"` after an answer, with the model (`llm`)
  and what llama-server measured: `promptTokens`, `cachedTokens` and `promptTokensPerSec` when at least 64 prompt tokens
  were new, `answerTokens` and `answerTokensPerSec` from 16 answer tokens.
- **Shared serving.** A chat model from `config.json` is a file on your disk that nothing signed describes. The
  hub offers it to its owner's keys only: never to other owners through credits or trusted groups, and other
  owners do not see it in the node list. The hub shares a chat model only with positive evidence: the node
  reports the SHA-256 of the signed manifest it loaded the model from (`manifestSha256`), and it equals the
  manifest of that id and version in the hub's package store, a chat package. The node reports it for the model of an
  installed [chat package](#a-chat-model-from-a-package), only while its llama-server runs and may serve other owners
  ([Sandbox](#sandbox)). When that changes, the next heartbeat says so. A model without it (a local GGUF
  file, an older node, another model under a package's name) stays with its owner. The digest is the node's
  claim that it runs the signed package, not an attestation: a dishonest node could repeat a digest from the
  store. Until the model is loaded the node has not said whether others get it. The page Credits then goes by the hub's
  package of that id and version, and no job of another owner reaches the model.
- **Guest policy.** Chat models follow the same owner protections as every model ([node-linux/README.md](https://github.com/kinherd/kinherd/blob/main/node-linux/README.md)):
  offered and served only while the node serves. While paused the node still reports the model, so that your account pages
  can list it, but the hub sends it no request: requests get 404 `model_not_found` unless another node has it. And `llama-server` is **stopped**, so its memory goes back to you (set
  `keepLoadedWhenPaused` on a dedicated machine to avoid reloading). On Linux `llama-server` inherits the node's priority
  (nice 19, `SCHED_IDLE`, idle I/O class), and its CPU time counts as the node's own, so a generation never looks like
  "the user is busy".

## Tool calls

OpenAI tool calling works on node chat models end to end, streamed or not:

- **On the way in** `tools`, `tool_choice` and `parallel_tool_calls` reach llama-server unchanged, and so do the
  messages of a tool loop: an assistant message with `tool_calls` (and `content: null`) and `role: "tool"` messages
  with their `tool_call_id`.
- **On the way out** the answer keeps `message.tool_calls` and `finish_reason: "tool_calls"`; a stream relays
  llama-server's `delta.tool_calls` chunks as they come (arguments in parts, joined by `index`). A node without the
  `chat-stream` feature answers in one piece and the hub turns it into chunks, giving each tool call its `index`.
- **llama-server needs `--jinja`** to put the tools into the prompt with the model's chat template and to parse the
  model's tool calls (recent llama.cpp builds turn it on by default; older ones answer a request with tools with
  400). Set `"tools": true` on the model and the node adds it. Use a model whose template knows tools (Qwen 2.5 /
  3, Llama 3.1+, Mistral, Hermes, …); `url` servers you run yourself need it on their own command line.
- **Bounds**: the hub allows at most 128 tools and 256 KiB of tool definitions per request, at most 128 tool calls
  per assistant message; each tool needs `type: "function"` and a `function.name`, each tool call a
  `function.name` and string `arguments`, each `tool` message a `tool_call_id`. Anything else is a 400 before the
  node does work. The node checks only the `tools` array again (count, size, shape); a request sent to the node by
  anything other than the hub reaches llama-server with its `tool_calls` and `tool_call_id` unchecked.
- **Estimated usage**: when a node, or a provider's stream, ends without a usage part or reports 0 tokens, the hub
  counts about 4 characters per token, and at least `openai.minChatTokens`. Of the request it counts the messages,
  `tools`, `functions` and `response_format`, with 256 tokens for each image, sound or video (for an image in
  `image_url` also when its label is missing or wrong) and the decoded size of any other file; of the answer all text
  sent so far: content, reasoning, refusals and the arguments of tool and function calls. When a provider reports
  usage more than once in a stream, the last report counts. A `usage` object with that estimate has
  `"estimated": true` (the field is missing otherwise), and the metric `aigateway_tokens_estimated_total` has the
  estimated part of `aigateway_tokens_total`.
- **Everything else is unchanged**: keys, scopes, `local` keys, quotas, budgets, `openai.maxTokens`,
  `openai.chatTimeoutSec`, the audit log and `X-AIGW-Path*` apply as for any chat request. The tools themselves run
  on the client; neither the hub nor the node executes anything.
- **Sealing**: the OpenAI routes refuse sealed bodies (415) with or without tools. A sealed chat goes to the native
  API (`/v1/models/{id}/run`) and is answered in one piece, not streamed ([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md) §6). Linux and Mac nodes
  answer it in versions after 0.3.8; up to 0.3.8 they refuse it with 415. The node opens the request and passes it to
  llama-server like any other, so the same rules and limits of the node and the same prompt cache apply. The hub cannot
  read `max_tokens` in it: its `openai.maxTokens` does not count for a sealed chat, only the node's `maxTokens` does, so
  set a lower cap on the node. Only the status, the code of an error and the token counts leave the node readable.

## Anthropic Messages and the OpenAI Responses API

Node chat models are also served on the **Anthropic Messages API** (`POST /anthropic/v1/messages`, streaming,
tools, images, `count_tokens`, `GET /anthropic/v1/models`) and on the **OpenAI Responses API** (`POST
/openai/v1/responses`, stateless), so the Anthropic SDKs, other Messages API clients and the newer OpenAI SDK clients work against
your own machines. The hub translates each request to an OpenAI chat completion (`server/internal/apiconv`), runs it
on the node exactly like `/openai/v1/chat/completions` (same keys, scopes, *local only*, limits, budgets,
`openai.maxTokens`, `openai.chatTimeoutSec`, audit, `X-AIGW-Path*`), and translates the answer and every streamed
chunk back. Nodes need nothing new: they see an ordinary chat request. Field mapping, what is refused and the event
sequences: [SERVER.md](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#anthropic-messages-api-compatibility-anthropic) and the
`/responses` row of the OpenAI table.

A Messages API client against a node (the SDKs read these variables; the model is a node chat model id):

```sh
export ANTHROPIC_BASE_URL=https://<hub-host>/anthropic   # or the hub's LAN address for a local key
export ANTHROPIC_API_KEY=sk-aigw-…                          # a client key (sent as x-api-key)
curl -s $ANTHROPIC_BASE_URL/v1/messages -H "x-api-key: $ANTHROPIC_API_KEY" -H 'anthropic-version: 2023-06-01' \
  -H 'Content-Type: application/json' -d '{"model":"qwen3-coder-30b","max_tokens":256,"messages":[{"role":"user","content":"Hi"}]}'
```

Coding clients send long prompts and many tools: give the model `"tools": true` and a large `contextSize` (32k or more
for each slot), and raise `openai.maxTokens` / `openai.chatTimeoutSec` on the hub if answers are cut. Things that do not
carry over: `thinking` (ignored; the model's own reasoning output is not returned), `top_k` (dropped), server tools such
as web search (400), prompt caching (`cache_control` ignored, `count_tokens` is an estimate), and
`stop_reason: "stop_sequence"` (llama.cpp does not say which stop word matched, so it reads as `end_turn`).

The OpenAI SDK's Responses client:

```python
from openai import OpenAI
c = OpenAI(base_url="https://<hub-host>/openai/v1", api_key="sk-aigw-…")
r = c.responses.create(model="qwen2.5-1.5b-instruct", input="Write a haiku", store=False)
print(r.output_text)
```

The hub stores nothing: `store` is always `false`, `previous_response_id` and `conversation` are refused with 400
(send the whole history in `input`, including `function_call` and `function_call_output` items for a tool loop),
and only `function` tools are accepted. Sealed (E2E) bodies are refused on both APIs (415): the translation runs on
the hub, which cannot read a sealed body ([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md) §6).

## Memory, timeouts and macOS

- **systemd memory caps.** Without chat models the node's user unit has `MemoryHigh=1280M` / `MemoryMax=1536M`. With
  `llm` entries llama-server runs in a unit or scope of its own with its own cap, `memoryMaxMB` per model (default
  min(6144, the machine's memory - the node's cap - 1024 MB), more when `memoryMB` asks for it, see [Sandbox](#sandbox);
  `MemoryHigh` is 5/6 of it, no swap, `TasksMax=512`), and `kinherd-node install` (and `kinherd-node up`, when it adds
  the first model; after adding one by hand run `kinherd-node install` again) caps the node's service at
  `nodeMemoryMaxMB` (when it is not set, max(512, `memoryLimitMB` + 256) when models run inside the node (packages in
  its `models/` directory when `install` runs; run it again after the first package), else 512) with `MemoryLow=` at
  half of it. A node with one chat model may so use 1280 + 6144 MB by default with packaged models, 512 + 6144 MB
  without ([Sandbox](#sandbox)). Without a user manager llama-server stays in the node's cgroup. GPU memory is not
  covered by these limits.
- **Hub limits.** A chat request is bounded by the hub's `openai.chatTimeoutSec` (300 s by default) and its
  `max_tokens` by `openai.maxTokens` (4096), which a sealed chat does not pass; the node also caps it with `maxTokens`
  per model.
- **macOS.** `kinherd-node` runs on macOS (releases up to 0.3.7 do not hold it for a Mac: `go build ./cmd/kinherd-node`) and the
  llama.cpp adapter is the same; Homebrew's llama.cpp uses Metal. The guest policy sees there whether the
  Mac is on mains power and, from version 0.3.8, when the keyboard, the mouse or the trackpad was last used (the HID
  system's idle time, from `ioreg`), but not how busy other programs keep the processor. An older node cannot tell that
  you are using the Mac: it serves once `idleMinutes` have passed. Lowering the priority with `SCHED_IDLE` is
  Linux only. `kinherd-node install` writes a launchd user
  agent (`~/Library/LaunchAgents/dev.kinherd.node.plist`: `kinherd-node run` at login, background process type, low
  I/O priority, nice 19, which llama-server inherits; log in `~/Library/Logs/kinherd-node.log`), so `pair`, `install`,
  `up` work the same as on Linux. It keeps the guest policy as configured; on a dedicated Mac you may set
  `"policy": {"requireIdle": false}` yourself.

## Android phones (litert2 flavor)

The phone APK (`litert2`, arm64-v8a) carries llama.cpp as a JNI library, `libkinherd_llama.so`; the TV APK (`nnapi`)
carries none of it. The engine runs **in the app's process**: no `llama-server`, no separate binary and no network
listener of its own. It takes the same OpenAI chat completion body the hub relays to a Linux node and answers the
same `chat.completion` (tool calls, `reasoning_content`, `usage`, llama-server style `timings`), and it can stream
`chat.completion.chunk` objects.

- **Source.** llama.cpp is built from the source tarball of one upstream release tag (`app/build.gradle.kts`:
  `llamaCppTag`, `llamaCppSha256`). Gradle downloads the tarball once, checks its SHA-256 before every extraction,
  and CMake refuses a tree whose stamp is not that digest. The library reports the tag and digest it was built from.
  NDK and CMake are pinned (`ndkVersion`, `externalNativeBuild.cmake.version`); the Android Gradle plugin installs
  them when they are missing and their licence is already accepted.
- **Build.** Static llama.cpp, ggml CPU backend only (`armv8.2-a+dotprod+fp16`, the Tensor G2 baseline; the app
  checks `/proc/cpuinfo` for `asimddp` and `asimdhp` before it loads the library), no OpenMP, no KleidiAI, no
  Vulkan yet, always optimised (also in debug APKs).
- **Pinning.** A model is opened only with its SHA-256 pin: the app hashes the file through an open descriptor and
  hands llama.cpp the same descriptor (`/proc/self/fd/N`), so a file swapped at the path after the check is never
  loaded. A mismatch is refused before llama.cpp reads a byte. The guarantee holds at load time: llama.cpp maps the
  file, so a change made to that same file while it is loaded is not detected until the next load. Packages pushed
  into the app's external files directory (`…/files/models/`) can be rewritten by anyone with adb access; prefer
  packages installed from the hub (app-internal storage).
- **Status screen.** With chat packages installed, a *Chat models* card lists each one with its state (off, not
  loaded, loading, loaded, refused: revoked), model id, context size, the decode speed of its last answer and who can
  use it, and the endpoint (off, listening on 127.0.0.1:8089, port in use). It says *Only you* without a signed
  package, or when the hub's listing has `ownerOnly`, else what the listing says. A hub that does not send `ownerOnly`
  does not say when it lacks the package; then the model is yours only too. The TV build shows no such card.
- **Settings.** The only knobs are `contextSize` (256-32768, default 4096), `threads` (1-8, default 4: the big
  cores), `batch` (32-2048, default 512), `kvType` (`q8_0` default, or `f16`; q8_0 turns flash attention on) and
  `maxTokens` (cap and default for one answer), plus `cpuMask` and `gpuLayers` (0; above 0 only in a
  `-PllamaVulkan=true` debug build, whose engine also has llama.cpp's Vulkan backend: build it with the Android SDK's
  `cmake/<version>/bin` on PATH; Vulkan-Headers and SPIRV-Headers 1.3.275 are fetched pinned, build-time only). A q8_0 KV cache the model cannot take falls back to f16, reported in
  the engine's info.
- **Thread tuner.** Without `cpuMask` the engine times a few thread and CPU choices (a 32-token prompt batch and six
  single-token steps each, two rounds in alternating order, about 5-10 s on a phone): `threads` unpinned (the earlier
  behaviour), one thread per CPU above the slowest cluster, the fastest cluster alone, and every allowed CPU (for
  prompt batches the slow cores add throughput), all within the CPUs the app may use. It keeps the fastest for decode
  and, on its own, for prompt batches; each must be 3% faster than plain
  `threads`, or plain `threads` stays. Android gives a foreground service a smaller CPU set than the app on screen
  (Tensor G2: CPUs 0-5, without the two X1 cores 6-7, against 0-7 on screen), so the engine times them at load and
  again before the first request after the set changed. Only thread counts and CPUs change, never the arithmetic, so
  answers are the same. The choice is in the engine's info (`tune`, `threads`, `promptThreads`) and in the app log
  line "chat model … loaded". A package with `cpuMask` is never tuned. Measured on a Pixel 7 Pro serving with the
  screen off: 4.8 -> 9.6 tok/s decode (E2B Q4_0), the same answers.
- **KV cache between requests.** The engine keeps the last prompt in its KV cache (one per model) and reuses the
  tokens the next prompt starts with, but only within one *scope*:
  - **The owner** (the on-device endpoint) reuses the whole previous conversation, when the previous request was
    the owner's too.
  - **A sealed hub job's caller** gets a cache ticket: `cache_ticket` (43 characters, `[A-Za-z0-9_-]`) in the
    sealed answer. Sent back as the top-level `cache_ticket` of its next sealed request, that request reuses the
    whole common prefix with the caller's previous one (e.g. the same facts block, only the question differs).
    The ticket travels only inside sealed messages, so neither the hub nor another caller can present it. It is a
    random value signed by a key the engine makes when it loads: a ticket the phone did not issue, or one from
    before an engine reload, gets a new one (a new scope). A ticket in an unsealed request is ignored.
  - **Every other request** (another scope, an unsealed hub job) reuses only the public part of its prompt: the chat
    template's header and the leading system messages, and only as far as an earlier *unsealed* hub job left them
    (the hub reads those anyway). The owner's and a sealed caller's messages, their system messages and tools
    included, never become public, so no request reuses (or can time) them, whatever its own messages say. After
    an unsealed hub job the cache is cut back to its public part. A service that keeps static text in the system
    message shares it only through unsealed jobs; within its own ticket it reuses everything anyway. Private data
    belongs in user messages either way.
  The buyer pseudonym is not a scope: the hub makes it and holds the buyer job keys, so it could seal a request as
  any buyer. What remains visible: a job can tell whether the previous hub job had the same system messages (it
  starts faster), and the hub, which sees how long a sealed answer takes, can tell that a request reused its
  caller's previous prompt. `timings.cache_n` is the number of reused tokens, `timings.prompt_n` the ones read,
  `timings.ttft_ms` the time to the first answer token. Each finished job writes one line to the app log with these
  numbers (never prompt or answer text); for a sealed job only the answer's tokens and speed and the total time,
  since its prompt size and cache hits would tell the owner about the caller's prompt. A model change starts empty.
- **MTP drafter (speculative decoding).** A package may ship a multi-token-prediction head for its model
  (`llm.mtp`, e.g. ggml-org's `mtp-gemma-4-E2B-it-Q4_0.gguf`, pinned by its `files[]` hash like a LoRA adapter;
  `llm.mtpDraft` 1-8 tokens per step, default 3). Off unless the package names one. The drafter runs in a second,
  small llama.cpp context next to the model's and reads its hidden states; each step the model checks the last token
  and the drafted ones in one batch and keeps the drafts its own sampler would have picked, so the answer does not
  change. The drafter's cache follows the model's (prefix reuse, scopes and cut-backs as above). It costs about
  150-200 MB more memory on E2B (its weights and buffers): when the phone has less than its size plus 512 MB
  available at load, the app leaves it out and says so in the log; when llama.cpp cannot use it (another model, no
  MTP head, a KV cache that cannot cut drafts, `gpuLayers` above 0), the engine runs without it and says why in its
  info (`mtp`: "on" or "off: …") and the "chat model … loaded" line. `timings.draft_n` and
  `timings.draft_n_accepted` count drafted and taken tokens; the job log line adds "drafts N of M taken" (not for a
  sealed job). Gate on the host (gemma-4-E2B Q4_0, the app's llama.cpp, CPU, 4 threads, with and without a LoRA
  adapter at 0.5): every answer byte-identical with and without the drafter, prefix reuse across scopes included;
  decode +33-41%, the first token ~25 ms later on a warm cache. Not yet measured on a phone.
- **Requests.** Only `messages`, `tools`, `tool_choice`, `parallel_tool_calls`, sampling (`temperature`, `top_p`,
  `top_k`, `min_p`, `presence_penalty`, `frequency_penalty`, `repeat_penalty`, `seed`), `stop`,
  `response_format`, `reasoning_effort`, `chat_template_kwargs.enable_thinking` and `max_tokens` /
  `max_completion_tokens` (capped) reach the engine. Images, audio, `n > 1` and `logprobs` are refused with 400;
  a prompt longer than the context is refused, not cut.
- **Switch.** Off by default. **Settings → Chat engine** in the app (the owner's; it writes `"chatEngine": true` to
  gateway.conf, which a recipe cannot set) loads the
  installed `chat` packages ([MODEL_PACKAGE.md](/docs/reference/model-package/#chat-packages)) and starts the on-device endpoint.
  Without it, or on the TV build, chat packages stay installed and unloaded; with it but no chat package installed,
  nothing starts.
- **Hub jobs.** The node announces each chat model in hello / heartbeat (`task: "chat"`, backend `llama.cpp-cpu`,
  `state` loading / loaded / failed). A package signed by a key the phone trusts comes with `manifestSha256`, the
  digest of the manifest it was loaded from, so the hub may offer it to other owners (*Other owners* below). One
  without a signature comes without a digest and serves its **owner only**. A `run` with
  `contentType: application/json` goes to the engine and the `result` carries `usage` (`input_tokens`, `output_tokens`). **Streaming:** once a chat model is loaded, the hello
  lists the `chat-stream` and `cancel` features ([NODE_PROTOCOL.md](/docs/reference/node-protocol/#chat-models-and-streaming)); a
  run with `"stream": true` is answered with `chunk` frames as the engine generates, then the usual `result` with the
  whole completion and its `usage`. A model that finishes loading after the hello is announced in a new hello at the
  next heartbeat with no job running (the link reconnects once). A `cancel` frame (or the link dropping) stops the
  answer, which ends with a 499 `cancelled` result (the hub then counts its own estimate); a sealed run goes on to its
  end. Sealed runs and runs
  without `stream` answer in one piece, and the hub turns those into server-sent events itself. One request at a
  time on the device; up to `queueSize` hub jobs wait, then 429 `busy`. An answer may take up to 600 s, then 504
  `timeout`. The revocation list applies as to any package
  ([REVOCATION.md](/docs/reference/revocation/)): every job is checked against it (with the chat package's manifest digest), and a
  chat model the list names is refused (503) and unloaded until the node restarts with a list that does not name it.
- **Other owners.** A job of another owner, or one the hub does not name an owner for, runs only when it came in a
  sealed envelope that this phone opened and the package is signed by a trusted key; else the answer is 403. The
  app says so in its hello (`sealed-others`), so a hub that relays unsealed chats sends those to another device that has the
  model. Without one it answers 412 `sealing_required`. Other owners therefore reach a chat model on a phone only with a
  sealed request to `/v1/models/{id}/run` (or through the proxy, [PROXY.md](/docs/api/proxy/)), not with the hub's
  OpenAI or Anthropic API. An older hub may pick the phone for an unsealed chat and then answers 502 `peer_unavailable`. A revoked package, a revocation list that is missing or too old, and a phone
  that is paused by the owner protections answer 503.
  - One answer has at most **400 tokens**, or the package's `maxTokens` if that is less. The owner's own requests keep
    `maxTokens`.
  - The prompt must fit the package's context (`contextSize`, default 4096 tokens), and prompt and answer together may
    take 600 s, as for the owner.
  - Such a job never waits for the engine: while it answers anything else, the job gets 429 `busy`. A job of the owner
    that waits goes first, so it waits for one answer of another owner at most. The on-device endpoint does not wait:
    after its 503 `busy`, no job of another owner starts for 5 s, so a retry gets in.
  - Battery, heat and the screen are checked before a job starts. An answer that runs is finished when the phone pauses.
  - The phone stores and logs no text of a request or an answer. The list of recent jobs and the audit log have the
    model, the time, the status and how long it took, the audit log also the size of the request. Until the next
    request the engine keeps the last prompt in memory, in the caller's own scope (*KV cache between requests*).
- **On-device endpoint** (for `kinherd-node gates` and local tests). OpenAI-style `GET /v1/models` and
  `POST /v1/chat/completions` on **127.0.0.1:8089 only** (`chatEndpointPort`), never on the LAN. Every request needs
  `Authorization: Bearer <token>`: a new random token **every time the endpoint starts**, in the app's private
  storage, `/data/data/<app id>/files/chat-endpoint.token` (mode 0600, compared in constant time), so read it
  fresh in each session. If the port is taken (another app listens on it) the endpoint does not start, the token
  file is removed and the status screen and log say `chat endpoint: port 8089 in use`: do not send a token there.
  Bodies at most 4 MiB, with a Content-Length; JSON nested at most 32 levels (checked on the parsed document, and
  again by the engine's own parser), at most 4 `stop` strings of 256
  characters, `response_format` at most 64 KiB, at most 128 `tools` in 256 KiB (else 400). At most 4 connections at
  once, one request each, whose headers and body must arrive within 10 s. One request at a time: while the engine
  answers anything else the endpoint says 503 `busy` (Retry-After: 1). `"stream": true` is answered as server-sent
  events while the engine generates (chunked transfer, one `chat.completion.chunk` per event), then a usage chunk when
  `stream_options.include_usage` asks for it, then `data: [DONE]`; so `gates` measures the decode speed, not the
  whole request. A refusal before the first chunk (busy, still loading, a bad body) is a plain HTTP error; a failure
  after it ends the stream with an error event and no `[DONE]`; a client that disconnects cancels the answer, also before the first chunk (during prefill; a client that half-closes its side after the request counts as disconnected). From a computer with the phone on USB (the token can be read with `run-as` only from a
  debuggable build, i.e. the debug APK, app id `dev.kinherd.app.debug`: it installs next to the release app
  `dev.kinherd.app` with its own data, gateway.conf (`/sdcard/Android/data/dev.kinherd.app.debug/files/`) and
  packages; while the release app runs, give the debug app another `port` and `chatEndpointPort` in its gateway.conf):

  ```sh
  adb shell run-as dev.kinherd.app.debug cat files/chat-endpoint.token > chat.token
  P=8089   # the debug app's chatEndpointPort (another one while the release app's endpoint is on)
  adb forward tcp:$P tcp:$P
  curl -s -H "Authorization: Bearer $(cat chat.token)" http://127.0.0.1:$P/v1/models
  kinherd-node gates -url http://127.0.0.1:$P/v1 -key-file chat.token -model gemma-4-e4b-it -ctx 4096 -min-tps 3
  adb forward --remove tcp:$P
  ```

## Without a node at hand

The hub's test node has an echoing chat model that streams:
`go run ./cmd/fakenode -hub ws://localhost:8080 -token <node secret> -models stub-llm:chat`.
