---
title: "Troubleshooting"
description: "What to do when a step does not work: the first hour, running a hub, and problems of particular phones and TVs."
---

Start with the message you see. On a computer that is a node, `kinherd-node status` says whether it serves, whether it is
paused and why. `docker compose logs hub` in the `server/` folder shows what the hub does.

## The first hour

### The page at localhost:8080 does not open

- If `docker compose up` stopped with `set AIGW_ADMIN_KEY in .env`, that line in `.env` is still empty: run the `sed`
  command of the [Quickstart](/docs/getting-started/quickstart/#1-start-the-hub) again.
- `docker compose ps` in the `server/` folder must show the hub as running. If it keeps restarting,
  `docker compose logs hub` ends with the reason.
- On Docker Desktop, turn on *Settings → Resources → Network → Enable host networking* and run
  `docker compose up -d` again.
- If another program already uses port 8080, the log says `address already in use`. Stop that program first.

### I sign in and the sign-in page comes back

The browser threw the sign-in away, because it keeps it only over https or at `localhost`.

- Open `http://localhost:8080/admin`, not the hub's network address.
- Use Chrome. Safari drops it at `localhost` too.
- If the hub runs on another computer: `ssh -L 8080:localhost:8080 <hub computer>`, then open the same address.
- *Wrong admin key* means the key itself: use the whole value after `AIGW_ADMIN_KEY=` in `.env`. After a change there, run
  `docker compose up -d`. Ten wrong tries lock sign-in for 15 minutes.

### "kinherd-node pair" keeps waiting

It waits for you. Open the link it printed, or enter the code on the dashboard under **Add device**, *Approve a device*, and choose
**Approve**. A code is valid for 15 minutes; run `pair` again for a new one.

### "kinherd-node pair" finds no hub

The search works only inside one network, and not through every Wi-Fi access point or into Docker without host
networking. Name the hub: `kinherd-node pair http://localhost:8080` on the hub's own computer, or
`kinherd-node pair https://<hub-host>`.

### The node says "PAUSED"

That is the owner protection, not a fault. A computer serves only on mains power and after nobody has used it for 10 minutes; a phone only while it charges, with the screen off for 5 minutes, not hot and not on mobile data. While it is paused the
hub does not offer its models.

From version 0.3.8 a Mac pauses too while somebody uses its keyboard, mouse or trackpad.

To let a computer serve while you use it, or when it only serves models, set `"idleMinutes": 0` in the `policy` part of
`~/.config/aigw-node/config.json` and run `kinherd-node install --restart`. It still pauses on battery and, on
Linux, when other programs keep the processor busy. On a phone, change *Owner protections* in the app's settings.

### "kinherd-node up" finds no llama-server or no model

- `llama-server` must be on your `PATH`, or name it: `kinherd-node up --llama-server /path/to/llama-server`.
- The model file must end in `.gguf` and be in `~/.local/share/aigw-node/gguf/`, or name it:
  `kinherd-node up --model /path/to/model.gguf`.

### 404 `model_not_found`

No device that serves right now offers that model to your key. In this order:

1. The model may still be loading: wait for `chat model loaded` in the node's output.
2. The node may be offline or paused (above), or wait for approval: dashboard, **Nodes**, **Approve**.
3. The name must match exactly: `curl -s -H "Authorization: Bearer $AIGW_KEY" http://localhost:8080/openai/v1/models`.
4. The key may be limited to other models: dashboard, **Keys**.

### 412 `sealing_required`

The hub takes sealed requests only, such as one somebody else runs for you. Ordinary OpenAI apps reach it through
[`kinherd proxy`](/docs/api/proxy/) on your computer.

### 401 `unauthorized`

The key is wrong or revoked, or it is a **node** key. Apps need a **client** key.

### The installer stops: the release is not signed

The releases on GitHub have no signature yet, and the installer stops without one.
[Build the node, or install it from your own hub](/docs/getting-started/nodes/#what-you-can-install-today).

### The app does not accept the hub's address

The app connects over https only: "Enter your hub's address, the one shown next to the pairing code. It must be an https://
address." On your home network scan the QR code, or choose *Find the hub on this network*. From elsewhere the hub needs
a public https address.

### An app or web page gets a CORS error

The hub answers no requests from web pages of other addresses, because a key in a web page is public. Call it from a program or
a server.

### An update made things worse

On a computer, `kinherd-node update --rollback` (from version 0.3.8) goes back to the version before the last update. The newer
one is not installed again until you run `kinherd-node update --unblock`.

## Running a hub

### 503 `unavailable`

The device was lost while it worked on the request, or it could not load the model, and no other device could take over. Try
again a little later. If it stays, look at the dashboard's **Nodes** page. When every device with the model is paused or
offline, the answer is [404](#404-model_not_found) instead; only `/v1/embed`, which picks the model itself, answers 503 then too
(`no embedding model available`).

### A model package or recipe is refused on the device

The device does not trust the key that signed it. First check that the hub has the key in `AIGW_PUBLISHER_KEYS`. Then:

- **On a computer** run `kinherd-node pair <hub address> --again --publisher <your key id>` and approve it. From version 0.3.8
  a running node starts itself again with the new keys. An older one needs `kinherd-node install --restart`, or Ctrl-C and a new
  start with the options it had, such as `kinherd-node run --always`.
- **On a phone or TV** choose *Reset pairing* in the app's settings, then pair it again
  ([Add nodes](/docs/getting-started/nodes/#android-phones-and-tvs)). A paired device cannot pair again without the reset.

### 400 "… not an embedding model"

`/openai/v1/embeddings` takes only models that turn an image or a text into a vector. Call a classifier at
`POST /v1/models/{id}/run`.

### A streamed answer ends with an error event

The device went offline while it was answering (`peer_unavailable`, and no `[DONE]` at the end). The answer is incomplete: send
the request again.

### The node says "rejected token" or keeps reconnecting

- 401/403 on the upgrade: the key is wrong, revoked, or not a **node** key. The node retries at the slowest backoff
  (every 30–60 s).
- Close code 4409: the same node connected again elsewhere; the older session was superseded.
- Close code 4429: the hub's node limit is reached.

### Clients see 502 `peer_unavailable` or 504 `timeout`

502: the node gave an answer the hub could not use, or a streamed answer broke off. 504: the node did not answer within
`requestSec` (60 s; a chat has 300 s, `openai.chatTimeoutSec`). Check the node's status screen and the
hub's *Nodes* page. A lost connection, and a node's own 429 or 503, are retried on another node when one is free; other
errors of a node are passed through ([Routing](/docs/concepts/routing/)).

### Behind Cloudflare, every client has the same IP

`AIGW_TRUSTED_PROXIES` must be the address your reverse proxy connects **from**. Check with
`docker service logs ai-gateway_hub | grep '"path":"/healthz"'`: once it is right, public requests show the visitor's
address.

## Phones and TVs

### The TV's NPU is 400× slower than expected

**Symptom:** a model that should take ~22 ms per image on the TV's NPU takes ~9 s, `timings.invoke` is far above what
`benchmark_model` reports, and nothing errors.

**Cause:** given a file path, TFLite passes the model file's descriptor to the vendor NN HAL. SELinux may not let the
HAL read app files on shared storage (FUSE): on the tested TCL TV, `mtk_hal_neuralnetworks` was denied `fuse` reads.
NNAPI then **silently** runs the model on its in-process CPU reference path.

**Fix:** load delegated models from a memory-mapped buffer, not by path (the Kinherd app does this). To confirm, look for
`avc: denied` lines naming the model file:

```sh
adb logcat -b all | grep 'avc: denied' | grep -i fuse
```

The registry records this as a *works with tweaks* result for `efficientnet-lite4-int8` on the TV.

### The TV node will not start listening: port already in use

**Symptom:** a TV node configured with `"port": 8443` fails to bind, or answers with something that is not the node.

**Cause:** on Google TV, port 8443 is already used by the system (Google Cast). The phone's default port clashes on
the TV.

**Fix:** use the WebSocket node transport with `"listen": false` (the default). If the TV must
listen (HTTPS self-registration), pick another free port. Not `9443`: direct requests on the home network use that one.

### The TV stops answering a few minutes after power-off

**Symptom:** the TV node goes offline about 3 minutes after the screen is switched off, even though the Kinherd app holds
a wake lock.

**Cause:** TVs enter a low-power standby that suspends apps and networking regardless of wake locks. Depending on the
firmware, settings such as *Low Power Standby* or network standby control this.

**Fix:** treat a TV as an "only while switched on" node, and keep an always-on node (a phone on a charger, a mini PC)
for models that must always answer. The hub drops an offline node from routing after 90 s and routes to the next one.

### fp32 models fail on the TV's NPU

**Symptom:** `mobilenet-v2-fp32` reports `fails` on the MediaTek MDLA.

**Cause:** the MDLA does not run fp32 graphs, and NNAPI rejects the model for the NPU without fp16 relaxation.

**Fix:** the `nnapi` build enables `setAllowFp16(true)` (11.2 ms afterwards), or ship an int8 model. Set
`nnapiAccelerator` in the manifest (e.g. `"mtk-mdla_shim"`) to disable NNAPI's own CPU fallback, so a model that
cannot run on the NPU fails loudly instead of running slowly.

### Big models crash the TV

**Symptom:** loading a 330 MB fp32 CLIP model reboots the TV.

**Cause:** only about 700 MB of its 2.4 GB RAM was free. Set a conservative `memoryBudgetMB` (e.g. 300) on TV nodes and
keep large models on the phone or a server node.

### The phone node disconnects on battery

Doze cuts the WebSocket. Set `"keepAwake": true` or exempt the app from battery optimisation. On external power the
wake lock is held automatically.
