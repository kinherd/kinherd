# kinherd (JavaScript / TypeScript)

Helpers for calling a [Kinherd](https://kinherd.dev) hub with the official [`openai`](https://www.npmjs.com/package/openai)
package: the base URL (`<hub>/openai/v1`), the key from the environment, inline images as data URLs, and the hub's
`X-AIGW-Path` headers (was the request served on your LAN or through the cloud). Everything else is the normal OpenAI
client. `run()` calls image classifiers and embedding models on the hub's native API. Node.js 18+ (or any runtime with
`fetch`); ES modules; types included.

```sh
npm install openai ./sdk/js        # from a checkout of this repository
export KINHERD_HUB=http://localhost:8080 KINHERD_KEY=sk-aigw-…
```

```js
import { client, chat, pathOf, imagePartFromFile } from "kinherd";

const ai = client(); // new OpenAI({ baseURL: $KINHERD_HUB/openai/v1, apiKey: $KINHERD_KEY }); other options pass through

// chat, with the path the hub took
const { completion, path } = await chat(ai, "qwen2.5-1.5b-instruct", "Say hello in Portuguese", { max_tokens: 50 });
console.log(completion.choices[0].message.content, completion.usage.total_tokens);
console.log(path.local, path.detail); // true "hub-lan", or false "hub-public" through Cloudflare

// streaming is plain openai
const stream = await ai.chat.completions.create({ model: "qwen2.5-1.5b-instruct", stream: true,
  messages: [{ role: "user", content: "A haiku about routers" }] });
for await (const chunk of stream) process.stdout.write(chunk.choices[0]?.delta?.content ?? "");

// the Responses API works too (stateless: no previous_response_id, pass the history in input)
const r = await ai.responses.create({ model: "qwen2.5-1.5b-instruct", input: "Say hello in Portuguese" });
console.log(r.output_text);

// images go inline (the hub never fetches URLs); the model needs vision (an mmproj, docs/LLM.md)
const seen = await chat(ai, "qwen2.5-vl-3b", [{ role: "user", content: [
  { type: "text", text: "What is in this photo?" }, await imagePartFromFile("photo.jpg")] }]);

// the path of any call: .withResponse()
const { response } = await ai.embeddings.create({ model: "stub-text", input: "hello" }).withResponse();
console.log(pathOf(response));

// a local-only key refused off the LAN says what was missing (raised after one try: the hub sends
// X-Should-Retry: false, which the openai package obeys)
try {
  await ai.chat.completions.create({ model: "qwen2.5-1.5b-instruct", messages: [{ role: "user", content: "hi" }] });
} catch (e) {
  console.log(e.status, pathOf(e).missing); // 409 [ 'client-lan' ]
}
```

## Image and embedding models: `run()`

A classifier has no OpenAI endpoint. `run()` posts the image to `/v1/models/{id}/run` and needs no client object:

```js
import { run, HubError } from "kinherd";

const r = await run("efficientnet-lite4", "photo.jpg"); // a file path (Node.js), or the bytes
console.log(r.labels[0], r.raw.servedBy, r.raw.ms, r.path.local);
const { embedding } = await run("stub-text", { text: "hello" }); // text-embedding models take text
```

It throws a `HubError` with `code`, `status` (0 without an answer) and `message`. Besides the hub's own codes:
`unavailable` (the hub was not reached, or a proxy or login page answered instead of it), `outcome_unknown` (no answer
came back and the request may have run; `run()` never sends twice) and `protocol` (not a hub's answer, for example
because the address is a website). A chat model answers with a hint to use `chat()`.

This package does not seal requests, so a hub in hosted mode refuses its calls (412). The Python package can
([sdk/python](../python/README.md)). To use other accounts' devices, run
[`kinherd proxy`](../../docs/PROXY.md) and call that.

## The hub's address

The examples call a hub on the same machine. The compose files and the systemd unit of this repository let the API
(plain http) listen on that machine only, and the LAN port 8443 serves nodes, not clients. To call the hub from another
machine, do one of these:

- put a TLS reverse proxy in front ([docs/SERVER.md](../../docs/SERVER.md), "Reverse proxy") and use `https://hub.example.com`;
- on a home LAN you trust, open the API port: `AIGW_LISTEN=:8080` in the hub's `.env` (`server/docker-compose.yml`) or
  `hub.env` (systemd), or `AIGW_HTTP_PUBLISH=0.0.0.0:8080` in `.env` for `deploy/docker-compose.yml` (read "Client addresses and
  local-only" in [deploy/README.md](../../deploy/README.md) first). Then use `http://<the hub's address>:8080`. The key
  crosses the LAN in clear text.

Never put a client key in a web page: the hub sends no CORS headers on `/openai/v1` on purpose. Call it from your
backend.

## Old names

The package was called `aigateway`. To keep `import … from "aigateway"`, install it under that name:
`npm install openai aigateway@file:sdk/js`. `AIGW_HUB` and `AIGW_KEY` are read when `KINHERD_HUB` and `KINHERD_KEY` are
not set.

## Tests

Offline (a fake `fetch` and servers on 127.0.0.1):

```sh
cd sdk/js && npm install && npm test
```

The hub also speaks the Anthropic Messages API on `$KINHERD_HUB/anthropic` (the Anthropic SDKs and other Messages API clients with
`ANTHROPIC_BASE_URL`; [docs/LLM.md](../../docs/LLM.md#anthropic-messages-and-the-openai-responses-api)); this package is for the OpenAI SDK only.
