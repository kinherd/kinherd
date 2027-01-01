---
title: "Quickstart"
description: "Start a hub with Docker Compose, connect one computer and get a first answer from a chat model."
sidebar:
  order: 2
---

<!-- Imported from docs/QUICKSTART.md by pnpm sync:docs. Edit the source. -->

Kinherd is free, open-source software that lets your apps use AI models running on the phones, TVs and computers you
already own, through one small server you run yourself. That server is the **hub**. A device that runs models is a
**node**.

You start a hub, connect one computer and ask a chat model a question. Hub and node can be the same computer, and
this page assumes they are.

You need a Mac or a Linux computer with Docker (with Compose), `git`, `openssl`, [Go](https://go.dev/dl/) 1.27.1 or
newer, and Chrome. The model on this page takes 1.1 GB of disk space.

## 1. Start the hub

The hub's port 8080 is open to your whole network, over plain http. Start it only on a network you trust, not on a server
with a public address; [Run a hub](/docs/getting-started/hub/#reach-it-from-other-devices)
says how to close the port.

On Docker Desktop, first turn on *Settings → Resources → Network → Enable host networking*. Then:

```sh
git clone https://github.com/kinherd/kinherd && cd kinherd/server
cp .env.example .env
sed -i.bak -e "s/^AIGW_ADMIN_KEY=.*/AIGW_ADMIN_KEY=$(openssl rand -hex 32)/" \
           -e "s/^AIGW_KEY_PEPPER=.*/AIGW_KEY_PEPPER=$(openssl rand -hex 32)/" .env
docker compose up -d --build
grep ^AIGW_ADMIN_KEY .env      # the admin key: your password for the dashboard
```

Keep `.env` private. Never change `AIGW_KEY_PEPPER` later: every key you create depends on it.

**Check:** open <http://localhost:8080/admin> in Chrome and sign in with the admin key (the part after `=`). You see
*Overview*.

Without https, the dashboard keeps you signed in only at `localhost`, not at the hub's network address. Safari refuses
it at `localhost` too. If the hub runs on another computer, run `ssh -L 8080:localhost:8080 <that computer>` and open the
same address.

## 2. Connect this computer

Build the node program and pair it with the hub:

```sh
cd ../node-linux
go build -o ~/.local/bin/kinherd-node ./cmd/kinherd-node
export PATH="$HOME/.local/bin:$PATH"
kinherd-node pair http://localhost:8080
```

`pair` prints a link that ends with `?code=` and a code. Open it in Chrome, check that the computer it shows is yours,
and choose **Approve**. `pair` then says that no publisher key is trusted. That is fine: the chat model on this page
does not need one.

**Check:** `pair` ends with `Paired with home-hub`.

## 3. Give it a chat model

Install llama.cpp, the program that runs the model. On a Mac: `brew install llama.cpp`. On Linux: your distribution's
package or a build from [llama.cpp's releases](https://github.com/ggml-org/llama.cpp/releases), with `llama-server` on
your `PATH`. Then download a small model (Qwen2.5 1.5B Instruct, Apache-2.0 licence):

```sh
mkdir -p ~/.local/share/aigw-node/gguf
curl -fL -o ~/.local/share/aigw-node/gguf/qwen2.5-1.5b-instruct-q4_k_m.gguf \
  https://huggingface.co/Qwen/Qwen2.5-1.5B-Instruct-GGUF/resolve/main/qwen2.5-1.5b-instruct-q4_k_m.gguf
kinherd-node up --no-service      # finds llama-server and the model; press Enter to add it
kinherd-node run --always         # starts the node; leave it running in this terminal
```

**Check:** wait for the line `chat model loaded`. Until then the hub answers that it does not know the model.

## 4. Ask the first question

On the dashboard choose **Keys**, give the key a name and choose **Create**. Copy the secret: it is shown once. In a
second terminal:

```sh
export AIGW_KEY=sk-aigw-...       # the secret you copied
curl -s http://localhost:8080/openai/v1/chat/completions \
  -H "Authorization: Bearer $AIGW_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5-1.5b-instruct-q4_k_m","messages":[{"role":"user","content":"Say hi in Portuguese"}]}'
```

**Check:** the answer is in `choices`, under `message`, `content`. Your computer wrote it; the question did not leave it.

## 5. Connect an app

An app on this computer that lets you set an OpenAI address can use the hub:

| Setting | Value |
|---|---|
| Address (base URL) | `http://localhost:8080/openai/v1` |
| Key | the secret from step 4 |
| Model | `qwen2.5-1.5b-instruct-q4_k_m` |

Code examples: [Your first request](/docs/getting-started/first-request/).

## Keep it running

`run --always` stops when you close its terminal. To start the node at every login, stop it with Ctrl-C and run:

```sh
kinherd-node install
```

As a service the node is a guest on your computer: it answers only on mains power and after 10 minutes in which nobody
used the computer (a Mac cannot tell, so there it is 10 minutes after the node starts). Until then `kinherd-node status` says `PAUSED` and the hub does not offer the model. On a computer that
only serves models, set `"idleMinutes": 0` in the `policy` part of `~/.config/aigw-node/config.json` and run
`kinherd-node install --restart`.

## Next

- [Add nodes](/docs/getting-started/nodes/): another computer, an Android phone or a TV.
- [Run a hub](/docs/getting-started/hub/): reach it from other computers, https, accounts for your family.
- [Run image models](/docs/getting-started/image-models/): sign your own model packages.
- [Troubleshooting](/docs/troubleshooting/): if a step did not work.
