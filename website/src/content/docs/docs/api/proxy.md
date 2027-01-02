---
title: "Proxy for sealed hubs"
description: "kinherd proxy lets ordinary OpenAI apps work with a hub that takes sealed requests only: start it, pin your devices, and what works."
sidebar:
  order: 3
---

<!-- Imported from docs/PROXY.md by pnpm sync:docs. Edit the source. -->

A hub in [hosted mode](https://github.com/kinherd/kinherd/blob/main/docs/SERVER.md#hosted-mode), such as one somebody else runs for you, takes sealed requests only. Apps
that speak the OpenAI API do not seal. `kinherd proxy` runs on your computer, next to the app, and does it for them:

```
app ──OpenAI API──▶ kinherd proxy ──sealed──▶ hub ──sealed──▶ your device
     127.0.0.1                     https
```

The hub passes the request on without being able to read it. The device opens it, because it has to run the model: the
owner of a device could read what you send to it ([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md)). The hub still sees which key you use, the model, the
device, the time and the size.

On a hub of your own that is not in hosted mode you do not need the proxy. Apps call `/openai/v1` there directly.

## Start it

The proxy comes with version 0.3.8 of the `kinherd` command. Releases from that version on hold the command for Linux and
macOS; older ones have no proxy. Or build it from a checkout of the repository (Go 1.27 or newer):

```sh
cd server && go build -o ~/.local/bin/kinherd ./cmd/kinherd
```

Put a client key into a file that only you can read, and start the proxy once without a pin:

```sh
export KINHERD_HUB=https://<hub-host> KINHERD_KEY_FILE=~/.config/kinherd/client.key
kinherd proxy
```

It names the devices your key can use, each with its fingerprint (on a hub with credits also with the price of
each model), and ends. It leaves out a device whose name has other
characters than letters, digits, `.`, `_` and `-`.

- **Your own device:** compare the fingerprint with the one the device itself shows: in the app on the status screen
  ("Sealing key"), on a computer with `kinherd-node status` ("Sealing").
- **A device shared with you in a [group](https://github.com/kinherd/kinherd/blob/main/docs/GROUPS.md):** ask its owner what it shows.
- **A stranger's device:** you cannot check the fingerprint. You can only trust the one you see now, and pin it. Read
  [what that protects against](#a-device-of-somebody-you-do-not-know) first.

Then start the proxy with the devices you trust:

```sh
kinherd proxy -pin "my-phone=7c1e 0a59 d3b2 6f84 91ac"
```

Set two things in your app:

| Setting | Value |
|---|---|
| Base URL | `http://127.0.0.1:8090/openai/v1` |
| API key | any text; the proxy uses its own key |

```python
from openai import OpenAI

ai = OpenAI(base_url="http://127.0.0.1:8090/openai/v1", api_key="unused")
print([m.id for m in ai.models.list()])
answer = ai.chat.completions.create(model="qwen2.5-1.5b-instruct", messages=[{"role": "user", "content": "Say hello"}])
print(answer.choices[0].message.content)
```

| Flag | Meaning |
|---|---|
| `-hub URL` | the hub's address (`KINHERD_HUB`); `https`, or `http` for a hub on the same computer |
| `-key-file FILE` | the client key (`KINHERD_KEY_FILE`, or the key itself in `KINHERD_KEY`) |
| `-pin NAME=FINGERPRINT` | a device your requests may run on; repeat it for more |
| `-trust-first-use` | instead of `-pin`, see below |
| `-port N` | another port than 8090 |

## What a pin is for

The hub says which key belongs to which device. Without a pin, a hub could name a key of its own and read your requests.
With a pin the proxy seals only to the device with that fingerprint, and refuses when the hub names another one. So it
does not start without a pin.

### A device of somebody you do not know

Nobody but its owner sees what such a device shows, and the hub may give each buyer another fingerprint for the same device
([E2E.md](https://github.com/kinherd/kinherd/blob/main/docs/E2E.md), *Per-buyer keys*). So you take the first fingerprint the hub names, and pin it:

- **What the pin does then:** each later request goes to the device you met first, or it is not sent. If the hub names
  another fingerprint under that name, or only other devices, your app gets the error `no_trusted_device`. The proxy does
  not change a pin by itself.
- **What it does not do:** it does not show that the first fingerprint was the right one. A hub that named a key of its
  own on that day could read your requests from then on. It also says nothing about the owner, who can read what you send
  to the device, with or without a pin. Send a stranger's device nothing that its owner must not read.

### Without a pin

`-trust-first-use` starts it all the same. The proxy then trusts the first device the hub names, and later also each new
device that the hub names without one it already trusts. It prints each of them, with the `-pin` to use from then on. Until
it ends, it refuses a name it knows with another fingerprint, and sends nothing to a new device while the hub also names one
it trusts. A hub could still name a device of its own at any time: use the flag only if you trust the hub for as long as the
proxy runs.

## What works

- `GET /openai/v1/models`: the models your key may use.
- `POST /openai/v1/chat/completions`: chats and tool calls.
- `POST /openai/v1/embeddings`: text, and images as `data:image/…;base64,…`, up to 64 inputs. Each input is a request of
  its own for the hub's limits.

Each model is for one task, and the list of models names it (`task`). Chats need a model for `chat`, texts to embed one for
`text-embedding`, and images to embed one for `image-embedding`. So texts and images cannot share one embeddings request.
The proxy asks the hub for the task before it sends the first request to a model, and refuses any other model with an error
that names its task. It also refuses a model whose task the hub does not name. Your request is not sent then, so it costs no
credits. Image classifiers do not work through the proxy: call them with [the Python client](https://github.com/kinherd/kinherd/blob/main/sdk/python/README.md).

Two cases are found out only by the answer, and that request has run and may have cost credits:

- The hub is older and does not say which task the model has on each device, and several devices offer the model. The proxy
  then knows only the task on the device that the hub names first, which may not be the one you have pinned.
- The device does something else than the hub says, or than it did before: once a model has done its task, the proxy does not
  ask for it again until an answer shows another one.

What to know:

- **No real streaming.** A sealed answer comes in one piece. With `stream: true` the proxy waits for the whole answer and
  sends it as one chunk, then `[DONE]`. Apps that stream work, but the text appears all at once.
- **A long answer can be cut off.** A reverse proxy or CDN in front of the hub may end a request that stays silent for too
  long, often after about 100 s. Ask for shorter answers with `max_tokens`. The proxy itself waits up to 10 minutes.
- **Which devices answer chats.** An Android phone that offers a chat model does, and so does a Linux or Mac node newer
  than version 0.3.8. Up to version 0.3.8 such a node opens only sealed texts and images for embeddings. Phones take no
  pictures in a chat.
- The Responses API, the Anthropic API and other OpenAI routes answer 404.

## What it costs

Nothing, unless the hub uses [credits](https://github.com/kinherd/kinherd/blob/main/docs/CREDITS.md). There your own devices come first, then those of your
[groups](https://github.com/kinherd/kinherd/blob/main/docs/GROUPS.md), both free, and then devices of other accounts, which cost credits. Their owners set the prices.

- Without a limit your key pays at most the price the hub suggests for the model and the size of the request. To pay less
  or more, give the key a limit: the proxy never goes above it, and sends no limit of its own. When every device is too
  dear, the answer is `max_price_exceeded` with the price.
- Each input of an embeddings request is a request of its own: 64 inputs cost 64 times the price. A device that is too
  dear for one of them gets none of them. When your credits do not cover all inputs together on
  any device it may use, the answer is `insufficient_credits` before the first one is sent. When the device changes in the
  middle, the proxy looks again and stops if your credits do not cover the rest. What your other programs spend meanwhile
  can still end the request in the middle.
- A price that rises while a request of your app is on its way does not count for it, unless the hub restarts in between.
  When a device stops being free, the proxy goes on with the next device you have pinned, free ones first.
- A pin comes before the price: of the devices you have pinned, the proxy takes the first one the hub names. That is the
  cheapest one when *Cheapest device first* is on for the key (*Credits* on your account page). With `-trust-first-use`
  the proxy keeps to the first device it met until it ends, whatever others cost.

## When something fails

- If a device refuses before it runs anything, the proxy tries again: with the device's new key after a restart, or with
  the next pinned device if this one cannot open sealed chats. In every other case it sends a request only once. The one
  exception is a batch of embeddings the hub slows down: it is refused before it runs, and sent again a second later.
- A chat with a Linux or Mac node up to version 0.3.8 fails with `unsupported_media_type` (415), or with `unavailable`
  (503) when the hub is newer and does not name the node for chats. Update the node.
- `outcome_unknown` means that the request was sent and no answer came back. It may have run. The OpenAI libraries do not
  repeat it by themselves.
- `no_trusted_device` means that the hub named devices, but none with a fingerprint you have pinned. Nothing was sent.
  Yours may be offline, or its app or node was installed again and has a new fingerprint:
  - Your own device keeps its name when you pair it again under it. So does one of a group, once its owner has shared it
    again. The error then says `job_key_mismatch`: compare the new fingerprint and pin it.
  - A stranger's device gets a new name as well. The error then says `job_key_unpinned`, and you cannot tell it from a device
    you never used. Where the hub gives each buyer another fingerprint, pairing the device again is enough for that.
    `job_key_mismatch` means here that the hub names another fingerprint under the same name. Pin a new one only if you
    would trust it as you did the first.
- Errors of the hub and of the device are passed on with their code and text.

## Who can use it

The proxy listens on 127.0.0.1 only, so other computers cannot reach it. Every program on your computer can, also those of
other people who are signed in there, and it uses your key for them.

Web pages are refused: a request with an `Origin`, one addressed to another name than `127.0.0.1` or `localhost`, and a
body that is not `application/json`. An app that is a web page inside, and sends an `Origin`, therefore does not work with
it.

It does not write requests, answers or your key to its output or to a file.
