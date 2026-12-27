# aigateway (JavaScript / TypeScript)

A few lines on top of the official [`openai`](https://www.npmjs.com/package/openai) package for calling an AI
gateway hub: the base URL (`<hub>/openai/v1`), the key from the environment, inline images as data URLs, and the
gateway's `X-AIGW-Path` headers (was the request served on your LAN or through the cloud). Everything else is the
normal OpenAI client. Node.js 18+ (or any runtime with `fetch`); ES modules; types included.

```sh
npm install openai ./sdk/js        # from a checkout of this repository
export AIGW_HUB=http://192.168.1.10:8080 AIGW_KEY=sk-aigw-…
```

```js
import { client, chat, pathOf, imagePartFromFile } from "aigateway";

const ai = client(); // new OpenAI({ baseURL: $AIGW_HUB/openai/v1, apiKey: $AIGW_KEY }); other options pass through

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

Never put a client key in a web page: the hub sends no CORS headers on `/openai/v1` on purpose. Call it from your
backend.

## Tests

Offline (the client gets a fake `fetch`):

```sh
cd sdk/js && npm install && npm test
```

The hub also speaks the Anthropic Messages API on `$AIGW_HUB/anthropic` (the Anthropic SDKs and other Messages API clients with
`ANTHROPIC_BASE_URL`; [docs/LLM.md](../../docs/LLM.md#anthropic-messages-and-the-openai-responses-api)); this wrapper is for the OpenAI SDK only.
