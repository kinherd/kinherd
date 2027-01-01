// SPDX-License-Identifier: Apache-2.0

// Offline tests: the OpenAI client gets a fake fetch, never the network.
import { test } from "node:test";
import assert from "node:assert/strict";
import OpenAI from "openai";
import { baseURL, client, pathOf, chat, imagePart, HubError } from "../index.js";

for (const name of ["KINHERD_HUB", "KINHERD_KEY", "AIGW_HUB", "AIGW_KEY"]) delete process.env[name];

const seen = [];

async function fakeHub(url, init) {
  const body = JSON.parse(init.body || "{}");
  seen.push({ url: String(url), headers: new Headers(init.headers), body });
  const pathHeaders = { "X-AIGW-Path": "local", "X-AIGW-Path-Detail": "hub-lan", "Content-Type": "application/json" };
  if (body.model === "lan-only") {
    return new Response(JSON.stringify({ error: { code: "not_local", message: "this key is local only", type: "invalid_request_error" } }),
      { status: 409, headers: { "X-AIGW-Path-Missing": "client-lan", "Content-Type": "application/json" } });
  }
  if (body.stream) {
    const ev = ["Hel", "lo"].map((c) => `data: ${JSON.stringify({ id: "c1", object: "chat.completion.chunk", created: 1, model: body.model,
      choices: [{ index: 0, delta: { content: c }, finish_reason: null }] })}\n\n`).join("") + "data: [DONE]\n\n";
    return new Response(ev, { status: 200, headers: { ...pathHeaders, "Content-Type": "text/event-stream" } });
  }
  return new Response(JSON.stringify({ id: "c1", object: "chat.completion", created: 1, model: body.model,
    choices: [{ index: 0, message: { role: "assistant", content: "hi" }, finish_reason: "stop" }],
    usage: { prompt_tokens: 3, completion_tokens: 1, total_tokens: 4 } }), { status: 200, headers: pathHeaders });
}

const c = () => client({ hub: "http://hub.lan:8080/", key: "sk-aigw-test", fetch: fakeHub, maxRetries: 0 });

test("baseURL", () => {
  assert.equal(baseURL(), "http://localhost:8080/openai/v1");
  assert.equal(baseURL("https://ai.example.org/"), "https://ai.example.org/openai/v1");
  assert.equal(baseURL("https://ai.example.org/openai/v1"), "https://ai.example.org/openai/v1");
});

test("a key is required", () => {
  assert.throws(() => client(), /KINHERD_KEY.*AIGW_KEY/);
});

test("KINHERD_ names win over the old ones", () => {
  Object.assign(process.env, { AIGW_HUB: "http://old:1", AIGW_KEY: "old-key" });
  const old = client();
  assert.deepEqual([old.baseURL, old.apiKey], ["http://old:1/openai/v1", "old-key"]);
  Object.assign(process.env, { KINHERD_HUB: "http://new:1", KINHERD_KEY: "new-key" });
  const c = client();
  assert.deepEqual([c.baseURL, c.apiKey], ["http://new:1/openai/v1", "new-key"]);
  for (const name of ["KINHERD_HUB", "KINHERD_KEY", "AIGW_HUB", "AIGW_KEY"]) delete process.env[name];
});

test("chat answered by a web page", async () => {
  const page = async () => new Response("<html>welcome</html>", { headers: { "Content-Type": "text/html" } });
  const c = client({ hub: "http://hub.lan:8080", key: "k", fetch: page });
  await assert.rejects(chat(c, "llm", "hello"), (e) => e instanceof HubError && e.code === "protocol" && e.status === 200
    && e.message.includes("is http://hub.lan:8080/openai/v1 the hub's address?"));
});

test("chat returns the completion and the path", async () => {
  const { completion, path } = await chat(c(), "llm", "hello", { temperature: 0 });
  assert.equal(completion.choices[0].message.content, "hi");
  assert.equal(completion.usage.total_tokens, 4);
  assert.deepEqual(path, { path: "local", detail: "hub-lan", missing: [], local: true });
  const req = seen.at(-1);
  assert.equal(req.url, "http://hub.lan:8080/openai/v1/chat/completions");
  assert.equal(req.headers.get("authorization"), "Bearer sk-aigw-test");
  assert.deepEqual(req.body.messages, [{ role: "user", content: "hello" }]);
});

test("streaming is plain openai", async () => {
  let text = "";
  for await (const ch of await c().chat.completions.create({ model: "llm", stream: true, messages: [{ role: "user", content: "x" }] })) {
    text += ch.choices[0]?.delta?.content || "";
  }
  assert.equal(text, "Hello");
});

test("a local-only refusal says what was missing", async () => {
  await assert.rejects(c().chat.completions.create({ model: "lan-only", messages: [{ role: "user", content: "x" }] }), (e) => {
    assert.ok(e instanceof OpenAI.APIError);
    assert.equal(e.status, 409);
    assert.deepEqual(pathOf(e).missing, ["client-lan"]);
    return true;
  });
});

test("imagePart and pathOf on plain objects", () => {
  assert.deepEqual(imagePart(new Uint8Array([0x89, 0x50, 0x4e, 0x47]), "image/png"), { type: "image_url", image_url: { url: "data:image/png;base64,iVBORw==" } });
  assert.equal(pathOf({ "x-aigw-path": "cloud" }).path, "cloud");
});
