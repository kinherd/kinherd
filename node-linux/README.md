# Node for Linux and macOS (`kinherd-node`)

A model node for the Kinherd hub that runs on an ordinary computer: a laptop, a desktop, a Raspberry Pi, an x86 or arm64
server, or a Mac, where it serves chat models with llama.cpp ([docs/LLM.md](../docs/LLM.md)). The installer is for Linux
and the Mac. Releases up to 0.3.7 hold the node for Linux only, so on a Mac you build it from this directory
([Build](#build)) until the next one. It connects **outbound** to the hub over the WebSocket node protocol
([docs/NODE_PROTOCOL.md](../docs/NODE_PROTOCOL.md)), pairs with the device authorization flow
([docs/PAIRING.md](../docs/PAIRING.md)), installs signed model packages from matching recipes
([docs/RECIPES.md](../docs/RECIPES.md), [docs/MODEL_PACKAGE.md](../docs/MODEL_PACKAGE.md)) and runs them with TensorFlow
Lite (LiteRT) + XNNPACK on the CPU. It describes its hardware with a **device probe**
([docs/DEVICE_PROBE.md](../docs/DEVICE_PROBE.md)), which works on its own before pairing.

On a personal machine it is a **guest**: it runs as your own user (never root) from a systemd *user* service, serves
only on mains power while nobody uses the machine, pauses at once when you touch it, and runs at the lowest CPU and
I/O priority under a memory cap. `kinherd-node uninstall` removes every trace.

Three commands set a machine up (after the installer, or a binary on your `PATH`):

```
kinherd-node pair [HUB]     # shows a code; approve it on the hub (/account/devices, or Add device → Approve a device)
kinherd-node install        # the service: systemd user unit (launchd agent on macOS), started now and at login
kinherd-node up             # adds llama-server chat models it finds, restarts the service, waits until the node is online
```

```
kinherd-node probe          # what this machine has (JSON), no pairing needed
kinherd-node status         # serving or paused, and why; models; jobs
kinherd-node uninstall      # stop and delete everything
```

All three are safe to run again: `pair` keeps an existing pairing with that hub, `install` restarts the node only
when the service file changed, `up` never adds a model file twice. See [Three commands](#three-commands-pair-install-up).

## Design choices

- **Go, one binary, no cgo.** Same language and libraries as the hub (`github.com/coder/websocket`, the same
  canonical-JSON/Ed25519 rules, now cross-checked against the Android node's hub-signed vector). `GOOS=linux
  GOARCH=arm64|amd64` cross-compiles from any machine; there is no toolchain to install on a Pi.
- **The TFLite C API is loaded at run time** with `dlopen` ([purego](https://github.com/ebitengine/purego)) instead
  of being linked with cgo. The binary therefore starts (probe, pairing, status) on machines without the runtime,
  and picks up whichever compatible library is installed: Debian's `libtensorflow-lite` 2.14 (it exports the C API
  with XNNPACK compiled in) or an upstream `libtensorflowlite_c.so` (CMake/Bazel build, any 2.x). The interpreter
  applies the XNNPACK delegate by default, which is also what the Android node's `cpu`
  accelerator uses for uint8 models. The cost: the binary needs glibc's dynamic loader (it is "static-ish":
  no other shared library at start). `make static` builds a fully static probe/pairing-only binary (`-tags
  nolitert`) for musl systems.
- **Packages run on the CPU.** The probe reports Vulkan, OpenCL, CUDA, ROCm, OpenVINO and `/dev/accel` NPUs
  as *usable* or not; a package's `gpu` / `npu` accelerators are skipped with a note (the benchmark frame says
  `tweaks`, as on Android when it falls back).

## Build

```sh
cd node-linux
make            # dist/kinherd-node-linux-amd64 and dist/kinherd-node-linux-arm64 (CGO_ENABLED=0, ~8 MB each)
make static     # + *-static: no inference runtime, fully static
go build -o kinherd-node ./cmd/kinherd-node   # for the machine you are on, e.g. a Mac
make test       # unit tests (also run on macOS; the Linux-only parts are build-tagged)
```

Needs Go ≥ 1.27 (as `server/`). Version string: `make VERSION=<version>`.

## Install

**One command** (as your user, never root): downloads `kinherd-node` and, on Linux, a prebuilt TensorFlow Lite C library for
this machine's architecture from the latest `node-v*` GitHub Release (or from your hub), checks the publisher's signature on the
release's `SHA256SUMS` and the files against it ([docs/UPDATES.md](../docs/UPDATES.md#signed-sha256sums)),
installs them to `~/.local/bin` and `~/.local/lib/aigw-node/`, pairs, installs the service and prints the status:

```sh
curl -fsSL https://github.com/kinherd/kinherd/releases/latest/download/install.sh | sh -s -- \
  --publisher YOUR_KEY_ID --publisher-key RELEASE_KEY
```

From GitHub this works from the first signed release on; for a release without `SHA256SUMS.sig` the installer stops and
says so. `--publisher` names the key whose models the node may install (without a key of your own:
`9f0a19140a5e6b4f`), `--publisher-key` the project's [release key](../docs/RELEASE-KEYS.md), which signs the release, as
`keyId=publicKey`. The line with that key filled in: [kinherd.dev](https://kinherd.dev/docs/getting-started/nodes/#from-github). Add
`--hub https://ai.example.org` for a hub elsewhere; `--uninstall` removes everything. To check `install.sh` itself before
you run it: [docs/UPDATES.md](../docs/UPDATES.md#checking-installsh-before-running-it).

[`install/install.sh`](install/install.sh) `--help` lists the options (`--code`, `--name`, `--cert-sha256`,
`--version`, `--no-pair`, `--no-service`; `AIGW_RELEASE_URL` points it at another copy of the release, `file://`
included). The prebuilt runtime needs glibc 2.35 or newer; on older systems the script installs the node and says
to build the runtime as below. To install from files you downloaded first, use `gh release download` and run
`AIGW_RELEASE_URL=file://$PWD sh install.sh --version <tag>`.

**From your hub** (no GitHub access needed): `curl -fsSL https://<hub>/install.sh | sh` installs the hub's latest
release and pairs with that hub. On Linux the node then **updates itself** from the hub (signed manifest, trial run, rollback;
`"autoUpdate": false` in `config.json` turns it off, `kinherd-node update [--check]` checks now, and from version 0.3.8
`kinherd-node update --rollback` goes back to the version before). A Mac does not update itself: `kinherd-node status` says
when a newer version is there and shows the line that installs it. See [docs/UPDATES.md](../docs/UPDATES.md).

**Releases** come from `.github/workflows/node-release.yml` on a `node-v*` tag:
`kinherd-node-{linux,darwin}-{amd64,arm64}` (the Mac's, `darwin`, after 0.3.7),
`libtensorflowlite_c-linux-{amd64,arm64}.so` (TFLite 2.18.0 C API with XNNPACK, built by
[`release/build-tflite.sh`](release/build-tflite.sh) in `ubuntu:22.04`, arm64 cross-compiled, cached), the `kinherd`
admin CLI, `install.sh`, `SHA256SUMS` and the update manifest `release.json`, which `tools/release-to-hub.sh` signs and
pushes to a hub ([docs/UPDATES.md](../docs/UPDATES.md)). The Android APKs are built and signed outside CI and added with
the signatures.

By hand:

1. **The binary**, as your user:

   ```sh
   install -Dm755 dist/kinherd-node-linux-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/') ~/.local/bin/kinherd-node
   ```

2. **The inference runtime** (optional for probing; needed to serve models). The node looks for, in order:
   `tfliteLibrary` in config.json or `$AIGW_TFLITE_LIB`, then `libtensorflowlite_c.so` /
   `libtensorflow-lite.so.2.14.1` next to the binary, in `./lib`, `~/.local/lib`, `~/.local/lib/aigw-node`, then on
   the loader path.

   - **Debian testing/unstable** (and derivatives that carry it): `sudo apt install libtensorflow-lite2.14.1` (the
     only step that needs root, and only to install a distribution package). On Debian 13 the package comes from
     unstable; `node-linux/test/Dockerfile` shows the pinning.
   - **Anywhere else** (Raspberry Pi OS, Ubuntu LTS, Fedora, …): build the C library once, no root needed:

     ```sh
     git clone --depth 1 -b v2.18.0 https://github.com/tensorflow/tensorflow
     cmake -S tensorflow/tensorflow/lite/c -B tflite-build -DCMAKE_BUILD_TYPE=Release -DTFLITE_ENABLE_XNNPACK=ON
     cmake --build tflite-build -j"$(nproc)"
     install -Dm644 tflite-build/libtensorflowlite_c.so ~/.local/lib/aigw-node/libtensorflowlite_c.so
     ```

   `kinherd-node probe --summary` shows whether it was found (`usable compute APIs: tflite …`).

3. **Optional, for the probe and accelerators later:** being in the `render` (and `video`) group lets the node see
   GPU render nodes and `/dev/accel` NPUs; `vulkaninfo`, `clinfo`, `lspci` make the probe more precise.

## Three commands (pair, install, up)

| Command | What it does | Again |
|---|---|---|
| `kinherd-node pair [HUB]` | device flow: prints the approval URL and code, waits for the approval, stores the token and the hub pin (details below). `HUB` is a URL or a bare host name (`ai.example.org` means `https://`); without it the node looks for a hub on this network (mDNS) | says *Already paired* and changes nothing; `--again` pairs anew with the same hub ([Pair](#pair)), `kinherd-node reset` (or `unpair`, the same command) forgets the pairing and has the hub remove this machine's key |
| `kinherd-node install` | writes the service and starts it: the systemd user unit on Linux (below), a launchd agent `~/Library/LaunchAgents/dev.kinherd.node.plist` on macOS (background process type, low I/O priority, nice 19, log in `~/Library/Logs/kinherd-node.log`). `--no-start` only writes and enables it; `--restart` restarts after you edited `config.json`. `install-service` is the old name | rewrites the file only when it changed, and restarts only then |
| `kinherd-node up` | finds `llama-server` and GGUF models, adds them to `config.json` `llm`, installs or restarts the service, then waits until the hub has welcomed the node (connected, not pending approval) and its chat models are loaded, and prints the models it serves | adds nothing that is already configured, so the file stays as it is |

`kinherd-node up` in detail:

- **llama-server**: `$PATH`, then `/opt/homebrew/bin` (macOS), `~/.local/bin`, `~/llama.cpp/build/bin`,
  `~/src/llama.cpp/build/bin`, `/usr/local/bin`, `/usr/bin`, Linuxbrew and snap; `--llama-server PATH` names it.
  The absolute path goes into the config, because a service does not see your shell's `PATH`.
- **GGUF files**: `~/.local/share/aigw-node/gguf/`, llama.cpp's download cache (`$LLAMA_CACHE`,
  `~/.cache/llama.cpp`, `~/Library/Caches/llama.cpp`), the Hugging Face cache (`$HF_HUB_CACHE`, `$HF_HOME/hub`,
  `~/.cache/huggingface/hub`), `~/.lmstudio/models` and `~/models`, five levels deep. Projector files (`mmproj`),
  vocabulary-only files and files under 50 MB are skipped; a split model is listed once by its first shard.
- **Choosing**: on a terminal it lists what it found and asks (Enter takes the recommended one: the largest model
  that fits in half the RAM). `--yes` takes the recommended one without asking, and only when no chat model is
  configured yet; `--model FILE.gguf` (repeatable) adds exactly those. Without a terminal and without either flag
  it lists the files and adds nothing.
- **Defaults**: id from the file name (`Qwen2.5-1.5B-Instruct-Q4_K_M.gguf` → `qwen2.5-1.5b-instruct-q4_k_m`),
  4096 tokens of context for each slot below 12 GB of RAM, 8192 below 32 GB, 16384 from there; `parallel` 2 from 16 GB
  when the model fits in half the RAM with both contexts, else 1; `contextSize` is the two multiplied, because
  llama-server divides it by its slots (before version 0.3.8 the slots shared one context);
  `gpuLayers` 99 on Apple Silicon (Metal), llama.cpp's own default elsewhere; `args` `["--jinja"]` (tool calls with
  the model's chat template); `memoryMB` estimated; `sha256`, `binarySha256` and `librarySha256`, the digests of the
  model, llama-server and its libraries, so a swapped file is refused ([docs/LLM.md](../docs/LLM.md#pinning);
  `kinherd-node pin --reset` after an upgrade). Edit them in `config.json` afterwards ([docs/LLM.md](../docs/LLM.md)).
- **Your config is safe**: `up` edits `config.json` as JSON and changes only the `llm` list, so every other key, the
  guest `policy` above all, stays as you wrote it, and keys you never set keep their defaults. Before it rewrites an
  existing file it copies it to `config.json.bak-<UTC time>` (mode 0600). It never turns on
  `keepLoadedWhenPaused`, `--always` or anything else that weakens the guest policy.
- **Waiting**: up to `--timeout` (5 min). A node paused by the guest policy (on battery, machine in use) is online
  but loads no chat model until it serves: `up` says why and when it resumes at the earliest, and exits 0. A node
  still pending approval keeps it waiting (approve it on the hub's *Nodes* page). `--no-wait` skips the wait,
  `--no-service` leaves the service alone (a node you run by hand then needs a restart).
- Not paired yet: `up` stops and says to run `kinherd-node pair` first.

## Pair

```sh
kinherd-node pair ai.example.org --publisher 9f0a19140a5e6b4f
```

The node shows a code (`K7TQ-3MZA`) and the hub's approval URL. Open the hub dashboard → **Add device → Approve a
device**, enter the code, compare the fingerprint the hub shows (machine model, CPU, OS, RAM, source IP) and
approve. Approving a device request also approves the node; it connects without further clicks.

- `--publisher <keyId>` (repeatable) names the publisher keys you trust, read from the dashboard (the *Recipes* page
  lists them) or the pairing QR payload. Keys the hub offers are trusted only if listed (as on Android, so a hub or a
  man in the middle cannot slip in its own signing key). Without `--publisher`, an interactive terminal shows the
  offered keys and asks; `--trust-offered-keys` accepts them non-interactively. With no trusted key, signed packages and
  recipes are refused and recipes are not applied automatically.
- `--code K7TQ3MZA` redeems a pairing code (*Add device → Create code*) instead; the node is then pending until
  approved on *Nodes*. `--payload '<QR JSON>'` takes the whole QR payload (hub, code, publishers, certificate pin).
- `--cert-sha256 <hex>` pins a self-signed hub's certificate (SHA-256 of the DER); then only that certificate is
  accepted, from the first request on.
- `--again` makes a new pairing with the same hub, for example to trust a publisher key you left out
  (`kinherd-node pair ai.example.org --again --publisher <keyId>`). It trusts only the keys named or confirmed this
  time, and the hub lists the machine as a new node that has to be approved. Once the new pairing is saved, the hub
  removes the old key and with it the old entry. Without `--again`, `pair` on a paired machine changes nothing; when the
  command names a `--publisher` key that is not trusted there, it says so and exits with 1 (from version 0.3.8; before, it
  ignored the key and exited with 0).
- `kinherd-node reset` (or `unpair`) forgets the token and the hub pin, keeps the models and has the hub remove the old
  key. When the hub cannot be reached or does not confirm it, `reset` and `pair --again` go on and say which node to
  remove on the hub yourself. `uninstall` does not tell the hub: run `reset` before it
  ([docs/PAIRING.md](../docs/PAIRING.md#4-unpairing)).
- From version 0.3.8 a running node follows within a few seconds: it finishes its jobs, then starts itself again with a
  new pairing, or ends after a `reset`. The command waits for that up to half a minute, because the hub closes the
  connection of a key it removes.
- **Hub pin:** once paired the node refuses to talk to another hub (pairing again elsewhere, or a changed `wsUrl`)
  and never drops or swaps a pinned certificate; `kinherd-node reset` forgets the pairing first.
- The token, the pin and the trusted keys are stored in `~/.config/aigw-node/credentials.json`, mode 0600 in a 0700
  directory, written atomically. The node refuses to start if that file is readable by others.

## Run

```sh
kinherd-node install              # writes ~/.config/systemd/user/kinherd-node.service, enables and starts it
kinherd-node status
journalctl --user -u kinherd-node -f
```

The unit (`dist/kinherd-node.service`) runs `kinherd-node run` with `Nice=19`, `CPUSchedulingPolicy=idle`,
`IOSchedulingClass=idle`, `CPUWeight=1`, `IOWeight=1`, `MemoryHigh=1280M`, `MemoryMax=1536M`, `MemorySwapMax=0`,
`NoNewPrivileges=yes` (with chat models `MemoryMax` is `nodeMemoryMaxMB`, by default max(512, `memoryLimitMB` + 256) MB when packaged models run in the node, else 512, and each llama-server
has its own cap; [docs/LLM.md](../docs/LLM.md#sandbox)). A user service runs while you are logged in, which is what the idle detection needs on a
laptop; on a headless box run `loginctl enable-linger $USER` so it starts at boot. `kinherd-node run` by hand does the
same in the foreground (it lowers its own priority the same way: nice 19, SCHED_IDLE, idle I/O class, a Go heap
limit of `memoryLimitMB`). From version 0.3.8 a node that is stopped first lets running jobs finish, chat answers
included, for up to 20 s on Linux and 3 s on a Mac; a second signal ends the wait. On a Mac a Ctrl-C in the terminal
also reaches llama-server and still cuts a chat answer.

### Being a good guest (`config.json` → `policy`)

| Key | Default | Meaning |
|---|---|---|
| `requireAC` | `true` | pause while on battery (`/sys/class/power_supply`; machines without a battery count as mains) |
| `requireIdle` | `true` | serve only after `idleMinutes` with no user input **and** no CPU load from other processes (the CPU-busy check applies only while this is on) |
| `idleMinutes` | `10` | the quiet period before serving |
| `maxOtherCpuPercent` | `25` | other processes' share of all CPUs (the node's own jobs never count) above which the machine is busy |
| `maxTempC` | `90` | pause while any thermal zone is this hot (0 = off) |
| `checkSeconds` | `2` | sampling period while the node serves: pausing happens within this time. A paused node looks every 10 s, or this often when it is longer |

On Linux user input comes from systemd-logind's idle hint for your sessions (GNOME, KDE and other desktops set it after
their own idle delay; text sessions from TTY activity) and from the keyboard/touchpad/mouse interrupt counters in
`/proc/interrupts`; no root, no input-device access. With neither available (a headless box) the machine counts as
idle once the CPU has been quiet for `idleMinutes`.

On macOS user input comes, from version 0.3.8, from the HID system's idle time (`ioreg`), and the CPU load of other
programs is not read, so of your own use only the keyboard, the mouse or the trackpad pauses the node. A Mac that only
serves sets `"requireIdle": false`.

When the node **pauses** it immediately sends a heartbeat that says so, and the hub stops routing to it (no reconnect,
no failed requests). The heartbeat still lists the models, for the pages of your account; only an older hub, which would
route by the list, gets none. The node refuses any run that still arrives with 503 + `retryAfter`, and lets a running
job finish (tens of milliseconds). It **resumes** only after a full quiet period. Recipe installs and the start-up
benchmark also wait until the machine is idle.

- **The CPU-busy check is part of `requireIdle`.** With `requireIdle: false` the node serves regardless of other
  processes' CPU load (only `requireAC` and `maxTempC` still pause it). To serve on an always-on box but still back
  off under load, keep `requireIdle: true` and set `idleMinutes: 0`: a busy CPU then pauses at once and the node
  resumes on the first quiet sample (one every 10 s while paused).
- **CPU load is measured from `/proc/stat` without steal time**, so in a VM the hypervisor running other VMs does
  not count as load.
- **`kinherd-node status`** reads `status.json`, which `run` rewrites on every serve/pause change, within 2 s after a
  job (at most once a second) and otherwise every 15 s.

`kinherd-node run --always` ignores the policy (dedicated machines, tests); `--idle-minutes N` overrides it once.

### Other settings (`~/.config/aigw-node/config.json`)

| Key | Default | Meaning |
|---|---|---|
| `name` | machine model | node label in `hello` |
| `threads` | half the CPUs, ≤ 4 | interpreter threads per model (a recipe's `numThreads` tweak wins) |
| `memoryLimitMB` | `1024` | budget for loaded models (`memoryMB` of each manifest) and the Go heap's soft limit; a model also needs `memoryMB` + 256 MB actually available |
| `nodeMemoryMaxMB` | max(512, `memoryLimitMB` + 256) with packages in `models/`, else `512` | with chat models: the memory cap of the node's own service (`kinherd-node install` writes it); llama-server has its own (`llm[].memoryMaxMB`) |
| `maxInFlight`, `queueSize` | `2`, `4` | jobs at once (the hub's `maxInFlight` may lower it); waiting jobs per model before 429 `busy` |
| `requireSignature` | `true` | refuse unsigned or unknown-publisher packages, also when copied into `models/` by hand |
| `autoApplyRecipes` | from pairing | apply recipes automatically (on when the publisher keys were confirmed) |
| `benchBudgetSec` | `30` | probe micro-benchmarks, run once when the machine is first idle and cached for 7 days (0 = never) |
| `sendProbe` | `true` | include the probe in `hello` |
| `requestTimeoutSeconds` | `60` | per job |
| `tfliteLibrary` | | explicit path of the TFLite C library |
| `llm` | | chat models served by llama.cpp's `llama-server`, started and supervised by the node ([docs/LLM.md](../docs/LLM.md)) |

### Files

| Path | What |
|---|---|
| `~/.config/aigw-node/` | `config.json`, `credentials.json` (token, hub pin, trusted keys; 0600) |
| `~/.config/aigw-node/sealing.json` | end-to-end sealing keys: the device key clients pin and the current/previous job key (0600; [E2E.md](../docs/E2E.md)). Deleting it gives the node a new identity: clients that pinned it refuse it until they re-pin |
| `~/.local/share/aigw-node/` | `models/<id>/` installed packages (verified, `.verified` hash cache), `cache/` generated reference models, `probe.json` last full probe |
| `~/.local/state/aigw-node/` | `status.json` (what `status` shows), `recipes.json` (last recipe and its tweaks) |
| `~/.config/systemd/user/kinherd-node.service` | the unit |

`$XDG_CONFIG_HOME`, `$XDG_DATA_HOME`, `$XDG_STATE_HOME` are honoured; `AIGW_NODE_HOME=/dir` puts all three under one
directory (containers, tests).

## What the node does with the hub

- **hello** with the device facts recipes match on and the full probe (`probe`, optional; DEVICE_PROBE.md),
  heartbeats every `heartbeatSec`, WebSocket pings every 20 s, reconnect with jittered exponential backoff (1 s →
  60 s; the slowest after close codes 4400/4401/4409/4429 or an HTTP 401/403 from the public URL).
- **run** jobs through the same API path as the phone: decode (JPEG/PNG/GIF, long side reduced to ≤ 1024), the
  manifest's preprocessing (`center-crop`, `resize`, `clip-two-view` with the CLIP mean padding), uint8 or float32
  NHWC/NCHW packing, invoke, dequantise, softmax/top-K or L2-normalised embeddings. The answer is the native run
  JSON (`model`, `output`, `ms`, `backend`, `servedBy`, `timings`) or the API error (404 `model_not_found`, 411,
  413, 415, 429 `busy`, 503 `unavailable`, 504).
- **sealed runs** ([E2E.md](../docs/E2E.md)): hello carries the signed `jobKey` (rotated weekly, announced in the
  next heartbeat); a run with `contentType: application/aigw-sealed` is opened with it (bound to the hub's name for
  the node, the model and no jti; 300 s freshness, replay cache), run as above, and answered
  `{"sealed": "…"}`. `kinherd-node status` shows the device key's short fingerprint to compare before pinning.
  `AIGW_SEALING=off` turns it off.
- **benchmark** frames after 5 runs per model (and for load failures), at most every 6 h, again after each welcome,
  or on the hub's request: `works` when the manifest's (or recipe's) first accelerator loaded, `tweaks` when it fell
  back (notes say why, e.g. `npu: no NPU backend in the Linux node yet`), `fails` with the error.
- **recipes**: verifies each signature with the trusted keys, takes the best one with `node.adapter: linux` (on a Mac
  also `mac`), and —
  when the machine is idle — downloads and verifies the packages exactly like the Android `PackageInstaller`
  (signed manifest first; model against the signed `sha256`; labels against `output.labelsSha256` or their
  `files[]` entry, refused when neither; the hub's ETag; size limits; staging directory + one rename, the previous
  version kept until the new one is in place, interrupted installs cleaned up at start), loads them with the
  recipe's tweaks, runs the verify benchmark (12 runs on a synthetic photo against `expect`; for a chat model one short
  answer and its tokens per second), then sends
  `benchmark` (not for a chat model) and `recipeStatus` (`applied` / `failed` / `skipped`, and `revoked` when its key or the
  recipe itself is no longer trusted). An applied recipe version is not re-applied on
  reconnect; from version 0.3.8 its last `recipeStatus` is sent again then, in case the link was already dead when it
  ended. From version 0.3.8, when the hub was not reached, answered 5xx or does not have a package yet, the
  download was cut, too little RAM was free for the model, the disk had no room for the model file and 1 GiB more, or a chat
  model did not load or answer, the node tries again after 1, 5, 30, 120 and then every
  360 minutes, as long as the hub still lists the recipe; without a connection to the hub it does not try, and no try
  counts. Any other failure (a signature, a digest, the benchmark) is not repeated until the recipe, the trusted
  publisher keys, the pairing or the node's version changes.

- **chat models** (`llm` in `config.json`, [docs/LLM.md](../docs/LLM.md), or a signed package from a recipe, which others
  can use too: [step by step](../docs/RECIPES.md#share-a-chat-model-from-a-computer)): `llama-server` for a GGUF model as a
  managed subprocess on localhost (health-checked, restarted on crash, stopped while paused), advertised with
  `task: "chat"`; the hello lists the `chat-stream` and `cancel` features, so answers stream to the hub as
  `chunk` frames and a `cancel` stops a generation.

### Old names (before the rename to Kinherd)

Releases before the rename called the binary `aigw-node`, the systemd user unit `aigw-node.service` and the macOS
launch agent `<reverse domain>.aigw-node`. Upgrades keep working:

- `install.sh` installs `~/.local/bin/kinherd-node` and keeps `~/.local/bin/aigw-node` as a link to it (deprecated;
  the node prints a note when called by that name). A release from before the rename (`aigw-node-linux-ARCH`) still
  installs.
- `kinherd-node install` (also `aigw-node install`, and `install.sh`, which runs it) stops and removes the old unit or
  launch agent before it starts `kinherd-node.service` / `dev.kinherd.node`, so the two never run at once.
  A node that updated itself from the hub keeps running under the old unit until then.
- The directories keep their names (`~/.config/aigw-node`, `~/.local/share/aigw-node`, `~/.local/state/aigw-node`,
  `~/.local/lib/aigw-node`): pairing, node key, sealing keys and models survive the upgrade.
- Environment variables: every `AIGW_X` keeps working; `KINHERD_X`, when set, wins over it.

## Uninstall

```sh
kinherd-node uninstall        # asks first; --yes to skip, --keep-binary to keep ~/.local/bin/kinherd-node
```

It stops and disables the service, removes the unit, the config, data and state directories (token, models,
cache, status) and the binary when it lives in `~/.local/bin`. The hub still lists the node: reject or revoke it on
the dashboard (*Nodes* / *Keys*). A library you built in `~/.local/lib/aigw-node` is removed with
`rm -r ~/.local/lib/aigw-node`.

## Tests

```sh
make test                                   # unit tests
AIGW_LAUNCHD_TEST=1 go test ./cmd/kinherd-node -run StartLaunchdReal  # macOS: agent start/restart on the real launchd (throwaway label)
node-linux/test/e2e.sh [WORK_DIR] [PKG] [IMG]  # Docker: local hub + Linux node container, nothing leaves the machine
node-linux/test/install-e2e.sh TFLITE_DIR      # Docker: the installer against a simulated release and a local hub
```

`test/install-e2e.sh` serves a simulated release (the node binary, a `build-tflite.sh` library from `TFLITE_DIR`,
`install.sh`, `SHA256SUMS`) from one container and a hub from another, then in a plain `ubuntu:22.04` container as an
unprivileged user: `curl … | sh -s -- --hub … --publisher …` → device-flow approval through the admin API → the
installer finishes (no systemd in the container, so it says to run `kinherd-node run --always`) → the recipe
installs the package → a real image runs through the hub on the release's TFLite library → a second install skips pairing → a
tampered `SHA256SUMS` is refused with nothing installed → root is refused → `--uninstall` leaves no file behind and
the hub stops listing the model. `PLATFORM=linux/amd64` runs it on amd64 (emulated on an arm64 Mac). The
systemd user service itself is not exercised (no user manager in the container).

Unit tests cover the probe parsers against fixture trees (`internal/probe/testdata`: Intel hybrid laptop on
battery with an NPU, Raspberry Pi 5, AVX-512/AMX server with an NVIDIA GPU, plus vulkaninfo/clinfo/rocminfo/
nvidia-smi outputs) and that no serial number or path leaks; canonical JSON and signatures against the Android
node's hub-signed cross vector and the repository's signed efficientnet manifest; package installation against a
fake hub (tampered model or labels, wrong ETag, unsigned or unknown-key manifest, labels without a signed hash,
wrong id/version, reinstall, crash recovery); protocol framing against a WebSocket test hub (hello with probe,
welcome, string and numeric run ids, 400/404/429 results, on-demand benchmark, recipes, approval, pause heartbeat
with `models: []`, 4401 → slowest backoff); device-flow polling (pending, slow_down, denied); the hub pin; the
guest policy and its signal parsers; the reference-model generator; and, on Linux with the library, the real
TFLite runtime.

`test/e2e.sh` builds the hub (`server/`) and the node for linux, generates a throwaway publisher key, signs a copy
of a model package and a Linux recipe with it, starts the hub in one container (published on 127.0.0.1 only) and
the node in another (Debian + `libtensorflow-lite`, unprivileged user), then: probe → device-flow pairing approved
through the admin API → `run` → the recipe is installed, verified and reported `applied` → a real image runs
through the hub → CPU load from another process pauses the node and the hub stops listing the model → it resumes
→ the registry has the node's benchmark. `KEEP=1` leaves the containers running; afterwards remove the test image
with `docker rmi kinherd-node-test`.
