// SPDX-License-Identifier: Apache-2.0

// Offline: a local-only refusal (409 not_local) is raised after one request with the client's default retries.
// The fake hub serves ../../testdata/not_local_refusal.json, which the hub's own test
// (server/internal/server/noretry_test.go) checks against what the hub sends.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import OpenAI from "openai";
import { client, pathOf } from "../index.js";

const refusal = JSON.parse(readFileSync(new URL("../../testdata/not_local_refusal.json", import.meta.url), "utf8"));

async function create(headers) {
  let calls = 0;
  const fetch = async () => {
    calls++;
    return new Response(JSON.stringify(refusal.body), { status: refusal.status, headers });
  };
  // The client's default maxRetries on purpose: that is what the README examples use.
  const c = client({ hub: "http://hub.lan:8080", key: "sk-aigw-test", fetch });
  let err;
  await assert.rejects(c.chat.completions.create({ model: "llm", messages: [{ role: "user", content: "x" }] }), (e) => {
    err = e;
    return e instanceof OpenAI.APIError;
  });
  return { calls, err };
}

test("a local-only refusal is sent once", async () => {
  const { calls, err } = await create(refusal.headers);
  assert.equal(err.status, 409);
  assert.equal(err.code, "not_local");
  assert.deepEqual(pathOf(err).missing, ["client-lan"]);
  assert.equal(calls, 1, "the refusal was retried");
});

test("without the header the openai default retries a 409", async () => {
  const headers = Object.fromEntries(Object.entries(refusal.headers).filter(([k]) => k.toLowerCase() !== "x-should-retry"));
  const { calls, err } = await create(headers);
  assert.equal(err.status, 409);
  assert.equal(calls, 3); // 1 + the default maxRetries of 2
});
