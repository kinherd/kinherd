# Quickstart: your own AI gateway in 10 minutes

You run a **hub** (one small Docker container), give it a model, add a **node** (a Linux machine or an Android
phone you already own), and call it with curl or an OpenAI SDK. Nothing leaves your network: the hub routes each
request to your node, and the node runs the model.

```
 your app / curl / OpenAI SDK ──HTTP + client key──▶ hub (Docker) ◀──outbound WebSocket── node (Linux box, phone, TV)
```

What is real today, so you are not surprised later:

| | Today | Later |
|---|---|---|
| Accounts | the hub's **admin key** is the owner account; you create client keys with it (admin API or dashboard) | self-service accounts with passkeys |
| OpenAI-compatible API (`/openai/v1`) | `GET /models`, `POST /embeddings` (image and text embedding models), `POST /chat/completions` | more endpoints as nodes gain model types |
| Chat (`/chat/completions`) | chat models on your own nodes: a Linux or macOS node runs llama.cpp's `llama-server` for a GGUF model ([LLM.md](LLM.md)); streaming, inline images for vision models, token usage. Optional pass-through to a cloud provider you configure (`openai.providers`) | chat on Android nodes |
| Native API (`/v1/models/{id}/run`) | every model a node runs: classification, embeddings | |
| Marketplace | **off** and frozen; your keys only reach your own nodes | opt-in, once its privacy design is done |
| Android APK | from GitHub Releases (no Play Store) | |

You need: Docker with Compose, `curl`, `openssl`, and the small `kinherd` admin CLI: download `kinherd-<os>-<arch>` (for example `kinherd-linux-amd64`) from
the latest `node-v*` release (with `SHA256SUMS`), or build it with Go 1.27 or newer as below. Commands
are for macOS or Linux.

## 1. Run the hub

```sh
git clone https://github.com/kinherd/kinherd && cd kinherd/server
go build -o ~/.local/bin/kinherd ./cmd/kinherd          # admin CLI: keys, signing, pairing codes (put ~/.local/bin on PATH)
kinherd keygen -out ~/.aigw -name publisher          # your publisher key: it signs the models your nodes may run
cp .env.example .env
sed -i.bak -e "s/^AIGW_ADMIN_KEY=.*/AIGW_ADMIN_KEY=$(openssl rand -hex 32)/" \
           -e "s/^AIGW_KEY_PEPPER=.*/AIGW_KEY_PEPPER=$(openssl rand -hex 32)/" \
           -e "s|^AIGW_PUBLISHER_KEYS=.*|AIGW_PUBLISHER_KEYS=$(cat ~/.aigw/publisher.pub)|" .env
docker compose up -d --build
curl -s localhost:8080/healthz                     # {"name":"home-hub","ok":true,…}
```

The hub runs with host networking so it can see your LAN and announce itself to nodes (the TLS node endpoint on
8443). The API and dashboard (plain http, port 8080) listen on `127.0.0.1` only. To use them from other machines,
put a TLS reverse proxy in front (set `AIGW_TRUSTED_PROXIES=127.0.0.1` in `.env` for a proxy on the same machine;
[SERVER.md](SERVER.md) "Reverse proxy"), or, on a trusted home LAN only, set `AIGW_LISTEN=:8080` in `.env` (the
marked line in `docker-compose.yml`). For a server on the internet use [deploy/](../deploy/README.md) instead. The
container runs read-only, without extra privileges, with memory, CPU and process limits and restarts by itself.
Every line of `.env` is passed to the hub, so any setting from SERVER.md's configuration reference can go there.
On Docker Desktop (macOS, Windows) turn on host networking in its settings (*Resources → Network*), or follow the
comment in `docker-compose.yml` to publish the ports instead.

**Upgrade note (server/docker-compose.yml):** the API and dashboard now listen on `127.0.0.1:8080` only, and
every line of `.env` reaches the hub. To keep the old all-interfaces behaviour, set `AIGW_LISTEN=:8080` in `.env`
(trusted LAN only). You need it for LAN clients and SDKs on `http://<hub>:8080`, the dashboard from another
machine on the LAN, and installing or pairing a node with `--hub http://<hub LAN address>:8080`. Nodes that are
already connected keep working over the LAN listener on 8443. Lines in `.env` that used to be ignored now apply
(for example `AIGW_ADMIN_ALLOW_FROM`, `AIGW_LISTEN`, `AIGW_DATA_DIR`): check yours.

`kinherd keygen` prints your key's **keyId** (16 hex characters, e.g. `5fc1404cb1ab66a5`). Note it: nodes trust
exactly the publisher keys you name when you pair them. `~/.aigw/publisher.key` is the secret half; keep it out of
git and backups you share.

The `.env` holds two secrets: `AIGW_ADMIN_KEY` (your owner key for the admin API and the dashboard) and
`AIGW_KEY_PEPPER` (every stored key hash depends on it; never change it once keys exist). Use them from your shell:

```sh
export AIGW_HUB=http://localhost:8080 AIGW_ADMIN_KEY=$(grep ^AIGW_ADMIN_KEY .env | cut -d= -f2)
```

The dashboard is at <http://localhost:8080/admin> (sign in with the admin key).

## 2. Create a client key

Apps call the hub with a **client key**, scoped to the models it may use, with optional rate limit and daily quota:

```sh
curl -s -H "Authorization: Bearer $AIGW_ADMIN_KEY" -d '{"name":"laptop","scopes":["*"]}' $AIGW_HUB/v1/admin/keys
# → {"key":{"id":1,"name":"laptop","kind":"client","prefix":"sk-aigw-HGfF",…},"secret":"sk-aigw-…"}
export AIGW_KEY=sk-aigw-…                          # the secret is shown once
```

Or on the dashboard: *Keys* → *Create*. Keys belong to the owner account `home` (the admin key's account). More
owners exist in the admin API (`/v1/admin/owners`) for the marketplace, which is off; self-service sign-up with
passkeys comes later.

## 3. Give the hub a model

Nodes install **signed model packages** from the hub, chosen by **recipes** (which model, on which devices, with
which tweaks; [RECIPES.md](RECIPES.md)). Take the EfficientNet-Lite4 image classifier from the `models-v1` release,
sign it and the example Linux recipe with your publisher key, and upload both:

```sh
REPO=$(git rev-parse --show-toplevel)
mkdir -p ~/aigw-models && cd ~/aigw-models
curl -fLO https://github.com/kinherd/kinherd/releases/download/models-v1/efficientnet-lite4-int8.tar.gz
echo "3694c9763fadf8654b71988687dde95e6ff4acf5610293350d345b9271a9bf81  efficientnet-lite4-int8.tar.gz" | shasum -a 256 -c
tar -xzf efficientnet-lite4-int8.tar.gz
kinherd sign -key ~/.aigw/publisher.key efficientnet-lite4-int8/manifest.json
kinherd package push efficientnet-lite4-int8
kinherd sign -key ~/.aigw/publisher.key -o recipe.yaml "$REPO/docs/examples/linux-cpu-efficientnet.yaml"
kinherd recipe push recipe.yaml
# → stored    linux-cpu-efficientnet v1 (keyId 5fc1404cb1ab66a5), pushed to 0 connected nodes
```

Download the package from the repository's releases (`gh release download models-v1 -R kinherd/kinherd`). To package your own
`.tflite` model, see [MODEL_PACKAGE.md](MODEL_PACKAGE.md).

## 4. Add a node

### A Linux machine (laptop, desktop, Raspberry Pi, server; amd64 or arm64)

One command, as your own user (never `sudo`). Once a release is on your hub (`tools/release-to-hub.sh`,
[UPDATES.md](UPDATES.md)), the hub serves the installer, which installs from and pairs with that hub, and keeps the
node updated afterwards:

```sh
curl -fsSL https://<your hub>/install.sh | sh
curl -fsSLk https://<hub LAN address>:8443/install.sh | sh -s -- --cert-sha256 <LAN fingerprint>   # on the LAN
```

Or straight from a GitHub release:

```sh
TAG=node-vX.Y.Z   # the release you want (see the Releases page)
curl -fsSL https://raw.githubusercontent.com/kinherd/kinherd/$TAG/node-linux/install/install.sh | sh -s -- --version $TAG --publisher <your keyId>
# a hub that is not on this network:  … | sh -s -- --hub https://<hub-host> --publisher <your keyId>
```

The installer ([node-linux/install/install.sh](../node-linux/install/install.sh), POSIX sh) detects amd64 or arm64
and the C library (glibc 2.35 or newer for the runtime: Ubuntu 22.04+, Debian 12+, Raspberry Pi OS 12), downloads
`kinherd-node` and a prebuilt TensorFlow Lite C library from the release, checks the publisher's signature on the
release's `SHA256SUMS` (`SHA256SUMS.sig`, with OpenSSL 3; [UPDATES.md](UPDATES.md#signed-sha256sums)) and both files
against it, installs them under `~/.local` (`bin/kinherd-node`, `lib/aigw-node/`), **pairs** the node, installs the
systemd user service and prints `kinherd-node status`. On the same network the node finds the hub by itself (mDNS),
shows its full certificate fingerprint and name and asks before pairing; `--fingerprint <full SHA-256>` (the
64-hex value, or the grouped form, from the dashboard's *Add device* page) picks it without asking, and `--hub` names a hub explicitly (another network, VLANs). Other
options: `--code` (redeem a pairing code instead), `--name`, `--version node-vX.Y.Z`,
`--no-service`, `--help`.

While it pairs, the installer prints a code (`UEFJ-3SDO`) and the approval page and waits. Open that page (with
accounts: `/account/devices`, signed in to your own account), enter the code, check that the machine shown is
yours, and approve; the installer carries on by itself. On a fresh hub without accounts the page is the
dashboard's **Add device → Approve a device** (`/admin/pair`). Automation can use the admin API:

```sh
ID=$(curl -s -H "Authorization: Bearer $AIGW_ADMIN_KEY" "$AIGW_HUB/v1/admin/device-auth?userCode=UEFJ-3SDO" \
     | python3 -c 'import json,sys; print(json.load(sys.stdin)["request"]["id"])')
curl -s -X POST -H "Authorization: Bearer $AIGW_ADMIN_KEY" $AIGW_HUB/v1/admin/device-auth/$ID/approve
```

If pairing stops with `--hub https://<hub> is required`, that node build predates LAN discovery: run the installer
again with `--hub http://<hub-address>:8080` (this needs the API reachable from the node: `AIGW_LISTEN=:8080`
or a reverse proxy, see step 1). Without systemd (containers, some minimal systems) the installer says
so; start the node with `kinherd-node run` under whatever supervises processes there. Uninstall with
`curl -fsSL …/install.sh | sh -s -- --uninstall` (stops the node, removes the binary, runtime, token, models and
the unit; reject the node on the dashboard afterwards).

To install from files you downloaded first (an offline or mirrored copy), fetch them with `gh` and point the installer at the folder:

```sh
mkdir aigw-release && cd aigw-release
gh release download -R kinherd/kinherd --pattern 'install.sh' --pattern 'SHA256SUMS*' \
  --pattern "kinherd-node-linux-*" --pattern "libtensorflowlite_c-linux-*"      # latest node-v* release
AIGW_RELEASE_URL=file://$PWD sh install.sh --version node-vX.Y.Z --publisher <your keyId>
```

`--publisher` is the key your node will trust for recipes and packages (yours); it also limits which keys may sign
the release. The project's release key (keyId `9f0a19140a5e6b4f`, [RELEASE-KEYS.md](RELEASE-KEYS.md)) is built into
`install.sh`; a release signed by another key needs `--publisher-key KEYID=BASE64` for that key. The old DEV key is
never trusted unless you pass it explicitly: the hub does not trust it by default either
(`AIGW_TRUST_DEV_KEY`, [SERVER.md](SERVER.md#upgrade-note-dev-key-off)).
A release location given by hand needs `--version` (the release you expect there).

A GitHub release has `SHA256SUMS.sig` only when it was published with `tools/release-to-hub.sh --upload-github`;
without it the installer stops (pass `--allow-unsigned` to rely on the sha256 checks alone, or install from the hub).

Within a minute the node downloads the package (verifying your signature), benchmarks it and reports
`Recipe: linux-cpu-efficientnet v1 applied`. **It is a polite guest:** it serves only on mains power and after the
machine has been idle for 10 minutes, and pauses the moment you use it. To try it right away, or on a dedicated
box, change `"idleMinutes": 10` to `0` in the `policy` block of `~/.config/aigw-node/config.json` and run
`systemctl --user restart kinherd-node` (or stop the service and run `kinherd-node run --idle-minutes 0` in a terminal).

**Add a chat model** (optional; needs llama.cpp's `llama-server` and a GGUF file, [LLM.md](LLM.md)):

```sh
kinherd-node up          # finds llama-server and GGUF models, asks which to add, restarts the node, waits until it is online
```

`up` backs up `config.json` before it changes it, touches only the `llm` list (never the guest policy), adds
nothing twice when you run it again, and prints the models the node serves. `--yes` picks the largest model that
fits in half the RAM without asking, `--model FILE.gguf` names one.

**Without the installer** (a binary you built or copied, or a Mac: `go build ./cmd/kinherd-node` in `node-linux/`),
the same three commands set the node up:

```sh
kinherd-node pair <your hub>      # prints the approval URL and code, waits for your approval
kinherd-node install              # systemd user service (a launchd agent on macOS), started now and at login
kinherd-node up                   # chat models, then waits until the hub has the node online
```

Each is safe to run again. Details: [node-linux/README.md](../node-linux/README.md#three-commands-pair-install-up).

### An Android phone or TV

1. Download the APK from the latest `node-v*` GitHub Release (no Play Store; `SHA256SUMS` lists its hash):
   `app-litert2-release.apk` for phones, `app-nnapi-release.apk` for Android TVs. Allow installing from your browser or file manager, and install it.
2. On the hub dashboard: **Add device → Create code**. It shows a QR code (`kinherd pair -name phone` prints the same
   QR in the terminal).
3. In the app: **Scan QR code** (or *Enter a pairing code*). The QR carries the hub address, the one-time code and
   the publisher keys to trust.
4. A node paired with a code starts **pending**: approve it on the dashboard's **Nodes** page. It is routed only
   after that.

The app talks to the hub over HTTPS only. On the same network it uses the hub's LAN endpoint (self-signed, pinned
through the QR code); from elsewhere the hub needs a public HTTPS address ([SERVER.md](SERVER.md)). The phone
serves only while it is charging, its screen has been off for 5 minutes, it is not hot and not on mobile data
(*Owner protections*, changeable in the app's settings).

### No device at hand?

A stub node speaks the real protocol with a fake embedding model (`stub-embed`, 8 dimensions). It needs a node key:

```sh
curl -s -H "Authorization: Bearer $AIGW_ADMIN_KEY" -d '{"name":"stub","kind":"node"}' $AIGW_HUB/v1/admin/keys
cd "$REPO/server" && go run ./cmd/fakenode -hub ws://localhost:8080 -token <node secret> &
```

## 5. Call it

```sh
curl -s -H "Authorization: Bearer $AIGW_KEY" $AIGW_HUB/v1/models          # what your nodes serve right now
curl -s -H "Authorization: Bearer $AIGW_KEY" --data-binary @photo.jpg \
  $AIGW_HUB/v1/models/efficientnet-lite4-int8/run
# → {"backend":"xnnpack-cpu","model":{"id":"efficientnet-lite4-int8","version":"1.0.0"},"ms":41,
#    "output":{"labels":[{"label":"…","score":0.078125},…]},"servedBy":"<node>","via":"home-hub",
#    "timings":{"decode":10.5,"invoke":29,"pack":0,"postprocess":0.1,"queue":0,"render":1.1,"total":40.7},…}
```

Every answer says where it ran (`servedBy`, `via`), how long each stage took (`timings`, ms) and **how it got
there** (`"path"`, plus the headers `X-AIGW-Path` and `X-AIGW-Path-Detail`).

**Is it local?** Look at the headers:

```sh
curl -s -o /dev/null -D - -H "Authorization: Bearer $AIGW_KEY" --data-binary @photo.jpg \
  $AIGW_HUB/v1/models/efficientnet-lite4-int8/run | grep -i x-aigw-path
# X-Aigw-Path: local            ← "Local ✓": the request and the node path never left your LAN
# X-Aigw-Path-Detail: hub-lan
```

`local` / `hub-lan` (or `direct-lan`, `ipc`) means nothing went over the internet: you called the hub's LAN address
and the node is linked to the hub over the LAN. `cloud` / `hub-public` means the request or the node link went
through the public URL (Cloudflare), and `cloud-provider` an upstream AI provider. The same shows up in
`tools/gateway_client.py run …` (`"served": "Local ✓"`), in the Android client (`Result.isLocal()`), on the
dashboard's audit log, on the Nodes page (*Hub link: LAN*) and in the gateway app's *Recent jobs* card. To make a key
refuse anything that is not local, create it with `"local": true` (dashboard: *Local only*); it then gets 409
`not_local` (and `X-AIGW-Path-Missing`) instead of going via the cloud. Details: [SERVER.md](SERVER.md#local-only-and-the-path-indicator).

**Chat.** With a chat model on a node ([LLM.md](LLM.md): `kinherd-node` starts llama.cpp's `llama-server` for a GGUF
file; or the stub node with `-models stub-llm:chat`, which echoes), call it like OpenAI:

```sh
curl -s -H "Authorization: Bearer $AIGW_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5-1.5b-instruct","messages":[{"role":"user","content":"Say hi in Portuguese"}]}' \
  $AIGW_HUB/openai/v1/chat/completions
# → {"id":"chatcmpl-…","object":"chat.completion","model":"qwen2.5-1.5b-instruct",
#    "choices":[{"index":0,"message":{"role":"assistant","content":"Olá!"},"finish_reason":"stop"}],
#    "usage":{"prompt_tokens":14,"completion_tokens":3,"total_tokens":17}}

curl -sN -H "Authorization: Bearer $AIGW_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5-1.5b-instruct","stream":true,"messages":[{"role":"user","content":"Count to 5"}]}' \
  $AIGW_HUB/openai/v1/chat/completions
# data: {"id":"chatcmpl-…","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"1"},…}]}
# …
# data: [DONE]
```

```python
import os
from openai import OpenAI

client = OpenAI(base_url=os.environ["AIGW_HUB"] + "/openai/v1", api_key=os.environ["AIGW_KEY"])
for chunk in client.chat.completions.create(model="qwen2.5-1.5b-instruct", stream=True,
                                            messages=[{"role": "user", "content": "A haiku about routers"}]):
    if chunk.choices:
        print(chunk.choices[0].delta.content or "", end="", flush=True)
```

Images go inline as `{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,…"}}` parts (a vision model
with its `mmproj`; the hub never fetches URLs). The same rules as every request apply: the key's scopes, *local
only* keys, rate and token limits (`usage` counts against `tpmLimit`), and the `X-AIGW-Path` headers. Small
wrappers that fill in the base URL and read those headers: [`sdk/python`](../sdk/python), [`sdk/js`](../sdk/js).

**OpenAI SDKs** also work against `/openai/v1` for model listing and **embeddings**. Those need an embedding model
(`task` `image-embedding` or `text-embedding`, e.g. CLIP on a phone, or `stub-embed` from the stub node); a
classifier such as EfficientNet answers 400 there and is called through the native API above.

```sh
pip install openai     # or: npm install openai
```

```python
import base64, os
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/openai/v1", api_key=os.environ["AIGW_KEY"])

for m in client.models.list():
    print(m.id, m.model_extra.get("task"))

img = "data:image/jpeg;base64," + base64.b64encode(open("photo.jpg", "rb").read()).decode()
emb = client.embeddings.create(model="stub-embed", input=[img])
print(len(emb.data[0].embedding), "dimensions")
```

```js
// node quickstart.mjs
import fs from "node:fs";
import OpenAI from "openai";

const client = new OpenAI({ baseURL: "http://localhost:8080/openai/v1", apiKey: process.env.AIGW_KEY });

for await (const m of client.models.list()) console.log(m.id, m.task);

const img = "data:image/jpeg;base64," + fs.readFileSync("photo.jpg").toString("base64");
const emb = await client.embeddings.create({ model: "stub-embed", input: [img] });
console.log(emb.data[0].embedding.length, "dimensions");
```

Or plain curl:

```sh
curl -s -H "Authorization: Bearer $AIGW_KEY" -H 'Content-Type: application/json' \
  -d "{\"model\":\"stub-embed\",\"input\":[\"data:image/jpeg;base64,$(base64 < photo.jpg | tr -d '\n')\"]}" \
  $AIGW_HUB/openai/v1/embeddings
```

`input` takes up to 64 items (image data URLs, `{"type":"image_url",…}` parts, or text for text-embedding models);
the hub never fetches remote `http(s)` image URLs. Full reference: [SERVER.md](SERVER.md), *API*.

## On the home network

Nodes and the hub find each other on the same network without configuration: the hub announces itself on the LAN,
nodes discover it when they pair, and after pairing they connect to the hub's LAN endpoint first and fall back to
the public address on their own (*LAN-first*, [NODE_PROTOCOL.md](NODE_PROTOCOL.md)). Home inference keeps working
when the internet is down. If your devices are on different subnets or VLANs, see *Segmented networks / VLANs* in
[SERVER.md](SERVER.md).

## Let other people use your hub

Family members or friends can get their own account and use the hub without your admin key
([ACCOUNTS.md](ACCOUNTS.md)). It needs `publicBase` set to the hub's https address with a domain name (passkeys
do not work on an IP address).

1. Dashboard → **Accounts** → *Create an invite*, and send the person the link (registration is invite-only by
   default; you can switch it to open or closed there).
2. They open the link, pick an account name and create a **passkey** (Touch ID, Face ID, Windows Hello, a phone or
   a security key; no password), and save the recovery codes shown once.
3. At `/account` they create their own client keys and add their own devices: the device shows a code, they enter
   it at `/account/devices` and approve it. Their keys reach only their own devices.

You keep full control in **Accounts**: limits per account, disable (signs them out and turns off their keys and
devices) and the account events log.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `kinherd-node pair` waits forever | The device request needs approval: dashboard → *Add device → Approve a device*, enter the code the node printed. Codes expire after 15 minutes; run `pair` again. |
| Node connected, but its models are missing from `/v1/models` | **Pending approval** (paired with a code): dashboard → *Nodes* → *Approve*, or `POST /v1/admin/approvals/{keyId}/approve`. Pending nodes connect but are never routed. |
| Model was there and disappeared; runs answer 503 `unavailable` with `retryAfter` | **Owner protections paused the node.** A phone serves only while charging, screen off ≥ 5 min, not hot, not on mobile data; a Linux node only on mains power and after `idleMinutes` without use or CPU load from other programs. The node withdraws its models and comes back by itself. See why: `kinherd-node status` (`Policy: PAUSED (…)`), the app's *Owner protections* card, or `protections` in `GET /v1/nodes` (admin key). |
| `404 model_not_found` | No online, approved, serving node has that model, or the key's `scopes` do not cover it (out-of-scope models look absent on purpose). Check `GET /v1/models` with the same key. On a Linux node, `kinherd-node status` shows whether the recipe was applied and why not. |
| Recipe `skipped` or packages refused on the node | The node does not trust the key that signed them: pair with `--publisher <your keyId>` (`kinherd-node reset`, then `pair` again), and make sure the hub has the key in `AIGW_PUBLISHER_KEYS`. |
| `400 … is a image-classification model, not an embedding model` | `/openai/v1/embeddings` only takes embedding models; call classifiers through `POST /v1/models/{id}/run`. |
| `404 … chat completions are not configured` | No node offers that chat model to this key (and no cloud provider is configured). Check `GET /openai/v1/models`; on the node, `kinherd-node status` shows the *Chat* models and why one is not loaded ([LLM.md](LLM.md)). |
| Browser `fetch` fails with a CORS error | `/v1` and `/openai/v1` send no CORS headers on purpose: call the hub from your backend, never put a client key in a web page. Only the public, key-less `/public/v1/*` endpoints allow the origins listed in `AIGW_PUBLIC_ORIGINS`. |
| `kinherd-node up` says *Paused by the guest policy* | The node is online but serves (and loads chat models) only on mains power after the machine has been idle (`idleMinutes`); leave it alone and it starts by itself, or see the `policy` note above for a dedicated box. |
| `401 unauthorized` | Wrong or revoked key, or a node key used as a client key (node keys only connect nodes). |
| Phone: "That hub address doesn't look right" | The app needs an `https://` hub. Pair it from the QR code on the same network (LAN endpoint), or give the hub a public HTTPS address. |

## Next

- [SERVER.md](SERVER.md): production deployment, every setting, the full API.
- [PAIRING.md](PAIRING.md): pairing flows and their threat model.
- [RECIPES.md](RECIPES.md), [MODEL_PACKAGE.md](MODEL_PACKAGE.md): publish your own models.
- [node-linux/README.md](../node-linux/README.md): the Linux node's policy, files and uninstall.
