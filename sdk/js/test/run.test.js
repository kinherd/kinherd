// SPDX-License-Identifier: Apache-2.0

// run() against a small hub on 127.0.0.1.
import { test } from "node:test";
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { client, run, pathOf, HubError } from "../index.js";

const PNG = Buffer.from("89504e470d0a1a0a", "hex");
const TASKS = { cls: "image-classification", text: "text-embedding", llm: "chat" };

/** Starts a server answering with answer(path): [status, headers, body], or null to hang up; calls use(url, requests). */
async function serve(answer, use) {
  const seen = [];
  const srv = createServer(async (req, res) => {
    const parts = [];
    for await (const p of req) parts.push(p);
    seen.push({ method: req.method, path: req.url, headers: req.headers, body: Buffer.concat(parts) });
    const got = answer(req.url);
    if (!got) return req.socket.destroy();
    res.writeHead(got[0], got[1]).end(got[2]);
  });
  await new Promise((ok) => srv.listen(0, "127.0.0.1", ok));
  try {
    await use(`http://127.0.0.1:${srv.address().port}`, seen);
  } finally {
    srv.closeAllConnections();
    await new Promise((ok) => srv.close(ok));
  }
}

function hub(path) {
  const model = path.split("/")[path.startsWith("/openai/") ? 4 : 3];
  if (path.startsWith("/openai/")) return [200, {}, JSON.stringify({ task: TASKS[model] })];
  if (model === "llm") return [415, {}, JSON.stringify({ error: { code: "unsupported_media_type", message: "body is not a JPEG" } })];
  const output = model === "text" ? { embedding: [0.5, 1] } : { labels: [{ label: "cat", score: 0.9 }] };
  return [200, { "X-Aigw-Path": "local", "X-Aigw-Path-Detail": "hub-lan" }, JSON.stringify({ model: { id: model }, output, servedBy: "tv" })];
}

async function refused(hub, model, input) {
  let err;
  await assert.rejects(run(model, input, { hub, key: "k" }), (e) => (err = e) instanceof HubError);
  return err;
}

test("an image", () => serve(hub, async (url, seen) => {
  const r = await run("cls", PNG, { hub: url + "/", key: "k" });
  assert.deepEqual(r.labels, [{ label: "cat", score: 0.9 }]);
  assert.deepEqual([r.embedding, r.raw.servedBy, r.path.local, r.path.detail], [undefined, "tv", true, "hub-lan"]);
  const { method, path, headers, body } = seen[0];
  assert.deepEqual([method, path, body], ["POST", "/v1/models/cls/run", PNG]);
  assert.equal(headers.authorization, "Bearer k");
  const { version } = JSON.parse(await readFile(new URL("../package.json", import.meta.url), "utf8"));
  assert.equal(headers["user-agent"], `kinherd-js/${version}`);
}));

test("the content type follows the input", () => serve(hub, async (url, seen) => {
  const dir = await mkdtemp(join(tmpdir(), "kinherd-"));
  try {
    await writeFile(join(dir, "a.png"), PNG);
    await run("cls", join(dir, "a.png"), { hub: url + "/openai/v1", key: "k" });
  } finally {
    await rm(dir, { recursive: true });
  }
  await run("cls", PNG, { hub: url, key: "k" });
  assert.deepEqual((await run("text", { text: "olá" }, { hub: url, key: "k" })).embedding, [0.5, 1]);
  assert.deepEqual(seen.map((s) => [s.headers["content-type"], s.body]),
    [["image/png", PNG], ["application/octet-stream", PNG], ["text/plain; charset=utf-8", Buffer.from("olá")]]);
  await assert.rejects(run("cls", undefined, { hub: url, key: "k" }), TypeError);
}));

test("a chat model says to use chat()", () => serve(hub, async (url) => {
  const e = await refused(url, "llm", { text: "hello" });
  assert.deepEqual([e.status, e.code], [415, "unsupported_media_type"]);
  assert.match(e.message, /llm is a chat model: use chat\(\)/);
}));

test("an error of the hub", () => serve(
  () => [409, { "X-Aigw-Path-Missing": "client-lan" }, JSON.stringify({ error: { code: "not_local", message: "local only" } })],
  async (url, seen) => {
    const e = await refused(url, "cls", PNG);
    assert.equal(e.message, "not_local (409): local only");
    assert.deepEqual(pathOf(e).missing, ["client-lan"]);
    assert.equal(seen.length, 1);
  }));

for (const [status, code] of [[403, "unavailable"], [502, "unavailable"], [200, "protocol"]]) {
  test(`a page with status ${status} that is not JSON`, () => serve(() => [status, { "Content-Type": "text/html" }, "<html></html>"], async (url) => {
    const e = await refused(url, "cls", PNG);
    assert.deepEqual([e.code, e.status], [code, status]);
    assert.ok(e.message.includes(`HTTP ${status} with a body that is not a JSON object`), e.message);
    assert.equal(e.message.includes("may have run"), status === 502);
  }));
}

test("a hub that is down", async () => {
  let down;
  await serve(hub, async (url) => { down = url; });
  const e = await refused(down, "cls", PNG);
  assert.deepEqual([e.code, e.status], ["unavailable", 0]);
  assert.ok(e.message.includes("cannot reach the hub at " + down), e.message);
});

test("an address that cannot be a hub's is not reported as sent", async () => {
  for (const [hub, says] of [
    ["localhost:8080", /localhost:8080 is not the address of a hub, which looks like http:\/\/localhost:8080 or https:/],
    ["http://127.0.0.1:port", /is not the address of a hub/],
    ["http://me:secret@127.0.0.1:9", /must not have a user name or password/],
    ["http://127.0.0.1:9 /openai/v1", /is not the address of a hub/], // valid only without the path behind it
    ["http://127.0.0.1:6000", /cannot reach the hub at http:\/\/127\.0\.0\.1:6000: bad port/], // fetch blocks this port
  ]) {
    const e = await refused(hub, "cls", PNG);
    assert.deepEqual([e.code, e.status], ["unavailable", 0], hub);
    assert.match(e.message, says);
    assert.doesNotMatch(e.message, /may have run|secret/);
  }
});

test("a key or timeout that cannot be used is a plain error, nothing is sent", () => serve(hub, async (url, seen) => {
  for (const key of ["sk-aigw-…", "sk-aigw-a\nb"]) {
    await assert.rejects(run("cls", PNG, { hub: url, key }), /^Error: the client key has a character that no key has/);
    assert.throws(() => client({ hub: url, key }), /the client key has a character/);
  }
  await assert.rejects(run("cls", PNG, { hub: url, key: "k", timeout: -1 }), RangeError);
  assert.deepEqual(seen, []);
}));

test("blanks and line breaks around the address and the key are dropped", () => serve(hub, async (url, seen) => {
  await run("cls", PNG, { hub: url + " ", key: "k\n" });
  await run("cls", PNG, { hub: `\n${url}/ `, key: "\n k" });
  await run("cls", PNG, { hub: url, key: "\ufeffk" });
  assert.deepEqual(seen.map((s) => [s.path, s.headers.authorization]), Array(3).fill(["/v1/models/cls/run", "Bearer k"]));
  const c = client({ hub: url + " ", key: "\nk" });
  assert.deepEqual([c.baseURL, c.apiKey], [url + "/openai/v1", "k"]);
  assert.throws(() => client({ hub: url, key: " \n" }), /no client key/);
}));

test("no answer after the request was sent", () => serve(() => null, async (url, seen) => {
  const e = await refused(url, "cls", PNG);
  assert.deepEqual([e.code, e.status], ["outcome_unknown", 0]);
  assert.match(e.message, /it may have run/);
  assert.equal(seen.length, 1);
}));

test("a redirect does not carry the key", () => serve(hub, async (other, got) => {
  for (const status of [302, 307, 308]) {
    await serve((path) => [status, { Location: other + path }, ""], async (url) => {
      assert.equal((await refused(url, "cls", PNG)).code, "protocol");
    });
  }
  assert.deepEqual(got, []);
}));
