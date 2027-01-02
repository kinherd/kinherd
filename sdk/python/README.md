# kinherd (Python)

Helpers for calling a [Kinherd](https://kinherd.dev) hub:

- chat, streaming, Responses and embeddings through the official [`openai`](https://pypi.org/project/openai/) package:
  the base URL (`<hub>/openai/v1`), the key from the environment, inline images as data URLs, and the hub's
  `X-AIGW-Path` headers (was the request served on your LAN or through the cloud). Everything else is the normal
  OpenAI client;
- `kinherd.run()`: image classifiers and embedding models on the hub's native API;
- `kinherd.sealing`: end-to-end sealed requests that the hub cannot read.

```sh
pip install ./sdk/python                # from a checkout of this repository; with sealing: "./sdk/python[sealing]"
export KINHERD_HUB=http://localhost:8080 KINHERD_KEY=sk-aigw-…
```

```python
import kinherd

client = kinherd.client()   # openai.OpenAI(base_url=$KINHERD_HUB/openai/v1, api_key=$KINHERD_KEY); kwargs pass through

# chat, with the path the hub took
reply, path = kinherd.chat(client, "qwen2.5-1.5b-instruct", "Say hello in Portuguese", max_tokens=50)
print(reply.choices[0].message.content, reply.usage.total_tokens)
print(path.path, path.detail)          # "local hub-lan", or "cloud hub-public" through Cloudflare

# streaming is plain openai
for chunk in client.chat.completions.create(model="qwen2.5-1.5b-instruct", stream=True,
                                            messages=[{"role": "user", "content": "A haiku about routers"}]):
    if chunk.choices:
        print(chunk.choices[0].delta.content or "", end="", flush=True)

# images go inline (the hub never fetches URLs); the model needs vision (an mmproj, docs/LLM.md)
reply, _ = kinherd.chat(client, "qwen2.5-vl-3b", [{"role": "user", "content": [
    {"type": "text", "text": "What is in this photo?"},
    kinherd.image_part("photo.jpg")]}])

# the Responses API works too (stateless: no previous_response_id, pass the history in input)
r = client.responses.create(model="qwen2.5-1.5b-instruct", input="Say hello in Portuguese")
print(r.output_text)

# embeddings, also plain openai
vec = client.embeddings.create(model="clip-l14-336", input=[kinherd.image_part("photo.jpg")["image_url"]["url"]]).data[0].embedding

# the path of any call: use with_raw_response
raw = client.embeddings.with_raw_response.create(model="stub-text", input="hello")
print(kinherd.path_of(raw).local)

# a local-only key refused off the LAN says what was missing (raised after one try: the hub sends
# X-Should-Retry: false, which the openai package obeys)
import openai
try:
    client.chat.completions.create(model="qwen2.5-1.5b-instruct", messages=[{"role": "user", "content": "hi"}])
except openai.APIStatusError as e:
    print(e.status_code, kinherd.path_of(e).missing)    # 409 ('client-lan',)
```

`kinherd.async_client()` returns an `openai.AsyncOpenAI` the same way.

## Image and embedding models: `run()`

A classifier has no OpenAI endpoint. `run()` posts the image to `/v1/models/{id}/run` and needs no client object:

```python
r = kinherd.run("efficientnet-lite4", "photo.jpg")           # a path, or the bytes
print(r.labels[0], r.raw["servedBy"], r.raw["ms"], r.path.local)
vec = kinherd.run("clip-l14-336", "photo.jpg").embedding
vec = kinherd.run("stub-text", text="hello").embedding       # text-embedding models take text
```

It raises `kinherd.HubError` with `code`, `status` (0 without an answer) and `message`. Besides the hub's own codes:
`unavailable` (the hub was not reached, or a proxy or login page answered instead of it), `outcome_unknown` (the request
was sent, no answer came back, and it may have run; `run()` never sends twice) and `protocol` (not a hub's answer, for
example because the address is a website). A chat model answers with a hint to use `chat()`.

## Sealed requests: `kinherd.sealing`

The body is encrypted to the node that runs it; the hub relays it without being able to read it
([docs/E2E.md](../../docs/E2E.md)). A hub in hosted mode takes nothing else: the calls above answer 412 there.

```python
from kinherd.sealing import chat_sealed, run_sealed

pins = {"my-phone": "7c1e 0a59 d3b2 6f84 91ac"}   # the fingerprint the node itself shows (app: status screen; kinherd-node status)
status, meta, answer = run_sealed(hub, key, "clip-l14-336", "image/jpeg", open("photo.jpg", "rb").read(), pins)
llm = "qwen2.5-1.5b-instruct"
completion, meta = chat_sealed(hub, key, llm, "Say hello", pins, max_tokens=50)
```

`run_sealed` returns error answers of the hub and the node; `chat_sealed` raises `SealingError` for them. Sealed chat comes
in one piece (no streaming) and needs a node that accepts it; others answer 415 `unsupported_media_type`.

When the hub names no device because none takes your request now, both raise `busy` or `rate_limited`, and nothing was sent.
`e.headers.get("Retry-After")` says in how many seconds to try again.

Without a pin both raise `job_key_unpinned` and send nothing: the hub names the key of each device, and could name one of
its own to read your request. What you can do depends on whose device it is:

- **Your own:** compare the fingerprint with the one the device itself shows, and put it into `pins`. For a device shared
  with you in a group, ask its owner what it shows.
- **A stranger's:** you cannot check the fingerprint, only trust the first one you see. Call once with
  `trust_on_first_use=True`: the fingerprint is then in `pins`. Save `pins`, and pass them from then on without
  `trust_on_first_use`:

```python
photo, pins = open("photo.jpg", "rb").read(), {}
run_sealed(hub, key, "clip-l14-336", "image/jpeg", photo, pins, trust_on_first_use=True)   # pins now names one device
run_sealed(hub, key, "clip-l14-336", "image/jpeg", photo, pins)                            # only that device, or an error
```

After that, a request goes to that device or is not sent:

- `job_key_unpinned`: the hub names only devices that are not in `pins`. Yours is offline, or it was installed again and now
  has a new name and a new fingerprint. You cannot tell which.
- `job_key_mismatch`: the hub names another fingerprint under the name of your device. It is another device or a key of the
  hub, or the device lost its sealing key. Your own device, or one of a group, also gets here when it was installed again
  and has its old name: compare the new fingerprint.

This does not show that the first fingerprint was the right one, and the owner of a device can read what you send to it,
with or without a pin. With `trust_on_first_use=True` left on, a device under a new name is trusted without an error whenever
the hub names none from `pins`.

On a hub with [credits](../../docs/CREDITS.md) a key without a limit pays at most the suggested price on another
account's device, and `meta["charged"]` is what a run cost. When every device is too dear, both functions raise
`max_price_exceeded` with the hub's reason. A pin comes before the price. To take the cheapest device each time, turn
on *Cheapest device first* for the key (*Credits* on your account page) and start each call with empty pins and
`trust_on_first_use=True`: it then trusts whatever device the hub names first.

When an answer of another account's device is no good, report it with the number the answer came with:

```python
import kinherd
from kinherd.sealing import SealingError

def report(number, reason):
    try:
        kinherd.report(number, reason, hub=hub, key=key)
    except kinherd.HubError as e:
        print("not reported:", e)                       # not_found: your own device answered, or it cost no credits

try:
    status, meta, answer = run_sealed(hub, key, "clip-l14-336", "image/jpeg", photo, pins)
    if status == 200 and not answer["output"].get("embedding"):
        report(meta["requestId"], "incomplete")
except SealingError as e:
    if e.request_id:                                    # an answer came, but it does not open
        report(e.request_id, "unreadable")
```

The reasons are `unreadable`, `incomplete`, `wrong`, `harmful` and `misuse`. An operator of the hub looks at the report. It
gives no credits back, and only a request that cost credits can be reported, with the key that made it
([docs/CREDITS.md](../../docs/CREDITS.md#reports)).

## The hub's address

The examples call a hub on the same machine. The compose files and the systemd unit of this repository let the API
(plain http) listen on that machine only, and the LAN port 8443 serves nodes, not clients. To call the hub from another
machine, do one of these:

- put a TLS reverse proxy in front ([docs/SERVER.md](../../docs/SERVER.md), "Reverse proxy") and use `https://hub.example.com`;
- on a home LAN you trust, open the API port: `AIGW_LISTEN=:8080` in the hub's `.env` (`server/docker-compose.yml`) or
  `hub.env` (systemd), or `AIGW_HTTP_PUBLISH=0.0.0.0:8080` in `.env` for `deploy/docker-compose.yml` (read "Client addresses and
  local-only" in [deploy/README.md](../../deploy/README.md) first). Then use `http://<the hub's address>:8080`. The key
  crosses the LAN in clear text.

## Old names

`import aigateway` still works and is the same package. `AIGW_HUB` and `AIGW_KEY` are read when `KINHERD_HUB` and
`KINHERD_KEY` are not set. The file `sdk/python/aigw_sealing.py` loads `kinherd.sealing`, for programs that load it by path.

## Tests

Offline (a mock transport and servers on 127.0.0.1):

```sh
pip install openai pytest cryptography && python -m pytest sdk/python/tests && (cd sdk/python && python -m unittest test_aigw_sealing)
```

The hub also speaks the Anthropic Messages API on `$KINHERD_HUB/anthropic` (the Anthropic SDKs and other Messages API clients with
`ANTHROPIC_BASE_URL`; [docs/LLM.md](../../docs/LLM.md#anthropic-messages-and-the-openai-responses-api)); this package is for the OpenAI SDK only.
