// SPDX-License-Identifier: Apache-2.0

// Thin helpers for calling a Kinherd hub with the official `openai` package: the base URL (<hub>/openai/v1), the key
// from the environment, inline images, and the X-AIGW-Path headers; and run() for the hub's native API.
import OpenAI from "openai";

export const DEFAULT_HUB = "http://localhost:8080";
export const HEADER_PATH = "X-AIGW-Path"; // local | cloud
export const HEADER_PATH_DETAIL = "X-AIGW-Path-Detail"; // ipc | direct-lan | hub-lan | hub-public | direct-public | cloud-provider
export const HEADER_PATH_MISSING = "X-AIGW-Path-Missing"; // on a local-only refusal: client-lan, node-lan, no-cloud

const USER_AGENT = "kinherd-js/0.1.0";

/** $KINHERD_<name>, or $AIGW_<name>, its name before Kinherd. */
function env(name) {
  const e = (typeof process !== "undefined" && process.env) || {};
  return e["KINHERD_" + name] || e["AIGW_" + name];
}

/** The OpenAI base URL of a hub: `<hub>/openai/v1` (`hub` defaults to $KINHERD_HUB, then localhost:8080). */
export function baseURL(hub) {
  const h = (hub || env("HUB") || DEFAULT_HUB).trim().replace(/\/+$/, "");
  return h.endsWith("/openai/v1") ? h : h + "/openai/v1";
}

function needKey(key) {
  const k = (key || env("KEY") || "").trim();
  if (!k) throw new Error("no client key: pass { key } or set KINHERD_KEY, formerly AIGW_KEY (a hub client key, sk-aigw-…)");
  if (!/^[\x20-\x7e]*$/.test(k)) throw new Error("the client key has a character that no key has, such as … or a line break: copy the whole key");
  return k;
}

/** An `OpenAI` client for the hub. Other options go to the OpenAI constructor. */
export function client({ hub, key, ...options } = {}) {
  return new OpenAI({ baseURL: baseURL(hub), apiKey: needKey(key), ...options });
}

/**
 * The hub refused a request, or gave no usable answer. `code` is the hub's error code (`unauthorized`,
 * `model_not_found`, `not_local`, …) or one of this library: `unavailable` (the hub was not reached, or something in
 * front of it answered), `outcome_unknown` (no answer came back after the request may have been sent: it may have run)
 * and `protocol` (an answer that is not a hub's). `status` is the HTTP status, 0 without an answer.
 */
export class HubError extends Error {
  constructor(code, message, { status = 0, headers, cause } = {}) {
    super(`${code}${status ? ` (${status})` : ""}: ${message}`, { cause });
    this.name = "HubError";
    this.code = code;
    this.status = status;
    this.headers = headers ?? new Headers();
  }
}

/**
 * How the hub served a request: `{ path: "local" | "cloud" | "", detail, missing: [], local }`. Takes a fetch
 * `Response`, `Headers`, an `OpenAI.APIError` or `HubError` (its `headers`), or a plain headers object.
 */
export function pathOf(x) {
  let h = x && x.headers !== undefined ? x.headers : x;
  const get = (k) => {
    if (!h) return "";
    if (typeof h.get === "function") return h.get(k) || "";
    const want = k.toLowerCase();
    for (const [name, v] of Object.entries(h)) if (name.toLowerCase() === want) return v || "";
    return "";
  };
  const path = get(HEADER_PATH);
  return { path, detail: get(HEADER_PATH_DETAIL), missing: get(HEADER_PATH_MISSING).split(",").filter(Boolean), local: path === "local" };
}

/**
 * One non-streaming chat completion: `{ completion, path }`. `messages` may be a string (one user message) or
 * OpenAI messages; `params` (temperature, max_tokens, …) go to `chat.completions.create`.
 */
export async function chat(c, model, messages, params = {}) {
  if (typeof messages === "string") messages = [{ role: "user", content: messages }];
  const { data, response } = await c.chat.completions.create({ ...params, model, messages }).withResponse();
  if (typeof data === "string") { // what openai makes of a 200 that is not JSON
    throw new HubError("protocol", `the answer is not JSON; is ${c.baseURL} the hub's address?`, response);
  }
  return { completion: data, path: pathOf(response) };
}

function toBase64(bytes) {
  if (typeof Buffer !== "undefined") return Buffer.from(bytes).toString("base64");
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s);
}

/** An `image_url` content part with the image inline as a data URL (the hub never fetches remote URLs). */
export function imagePart(bytes, mime = "image/jpeg") {
  return { type: "image_url", image_url: { url: `data:${mime};base64,${toBase64(bytes)}` } };
}

const MIME = { ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".gif": "image/gif" };

async function readImage(file) {
  const { readFile } = await import("node:fs/promises");
  const ext = (String(file).match(/\.[^./]+$/) || [""])[0].toLowerCase();
  return { bytes: await readFile(file), mime: MIME[ext] };
}

/** imagePart for a file (Node.js). */
export async function imagePartFromFile(file, mime) {
  const f = await readImage(file);
  return imagePart(f.bytes, mime || f.mime || "image/jpeg");
}

/** Refuses an address that fetch would refuse: fetch's error for it looks like one for a lost answer. */
function checkAddress(root, path) {
  let u;
  try { u = new URL(root + path); } catch { /* below */ }
  if (!/^https?:$/.test(u?.protocol)) {
    throw new HubError("unavailable", `${root} is not the address of a hub, which looks like ${DEFAULT_HUB} or https://hub.example.com`);
  }
  if (u.username || u.password) throw new HubError("unavailable", "the hub's address must not have a user name or password in it");
}

// fetch errors (code, or message without one) that come before the request is sent; after any other one it may have run.
const NOT_SENT = /^(bad port|ECONNREFUSED|ENOTFOUND|EAI_AGAIN|EHOSTUNREACH|ENETUNREACH|UND_ERR_CONNECT_TIMEOUT|UNABLE_TO_.*|CERT_.*|.*_CERT.*|ERR_TLS_.*|ERR_SSL_.*)$/;

/** One request to the hub: `{ status, headers, body }` with the JSON object of any answer, also of an error. */
async function call(root, key, method, path, { body, type, timeout }) {
  const what = `${method} ${path}`;
  const headers = { Authorization: `Bearer ${key}`, "User-Agent": USER_AGENT };
  if (type) headers["Content-Type"] = type;
  checkAddress(root, path);
  const signal = AbortSignal.timeout(timeout);
  let res, text;
  try {
    // a redirect is not followed: the key goes to no other address
    res = await fetch(root + path, { method, headers, body, redirect: "manual", signal });
    text = await res.text();
  } catch (e) {
    const why = e.cause?.message || e.cause?.code || e.message;
    if (!res && NOT_SENT.test(e.cause?.code ?? e.cause?.message)) throw new HubError("unavailable", `cannot reach the hub at ${root}: ${why}`, { cause: e });
    if (method === "GET") throw new HubError("unavailable", `${what}: no answer from the hub at ${root}: ${why}`, { cause: e });
    throw new HubError("outcome_unknown", `${what}: no answer after the request was sent (${why}); it may have run`, { cause: e });
  }
  if (res.type === "opaqueredirect" || (res.status >= 300 && res.status < 400)) {
    throw new HubError("protocol", `${what}: the hub answered with a redirect, which is not followed`, res);
  }
  let o;
  try { o = JSON.parse(text); } catch { /* not JSON: below */ }
  if (o && typeof o === "object" && !Array.isArray(o)) return { status: res.status, headers: res.headers, body: o };
  const not = `${what}: HTTP ${res.status} with a body that is not a JSON object`;
  if (res.ok) throw new HubError("protocol", `${not}; is ${root} the hub's address?`, res);
  const late = method !== "GET" && res.status >= 500 ? "; the request may have run" : "";
  throw new HubError("unavailable", `${not}, so not from the hub but from something in front of it (a proxy, a login page, bot protection)${late}`, res);
}

/**
 * Runs an image or embedding model on the hub's native API (`POST /v1/models/{id}/run`) and resolves to
 * `{ labels, embedding, raw, path }`. `input` is an image (the bytes, or a file path in Node.js) or, for a
 * text-embedding model, `{ text }`. Options: `hub` and `key` as in `client()`, `timeout` in ms. Sent once, never
 * repeated. Throws a `HubError`; chat models need `chat()`.
 */
export async function run(model, input, { hub, key, timeout = 100_000 } = {}) {
  let body, type;
  if (typeof input === "string") {
    const f = await readImage(input);
    [body, type] = [f.bytes, f.mime];
  } else if (input instanceof Uint8Array) {
    body = input;
  } else if (typeof input?.text === "string") {
    [body, type] = [input.text, "text/plain; charset=utf-8"];
  } else {
    throw new TypeError("run wants an image (bytes or a file path) or { text }");
  }
  const root = baseURL(hub).slice(0, -"/openai/v1".length);
  const k = needKey(key);
  const id = encodeURIComponent(model);
  // the hub looks at the bytes to tell which kind of image it is
  const r = await call(root, k, "POST", `/v1/models/${id}/run`, { body, type: type || "application/octet-stream", timeout });
  const { output, error } = r.body;
  if (r.status < 300 && output && typeof output === "object") {
    return { labels: output.labels, embedding: output.embedding, raw: r.body, path: pathOf(r.headers) };
  }
  let message = error?.message ?? "not the answer of a run";
  if ([400, 404, 415].includes(r.status)) {
    const m = await call(root, k, "GET", `/openai/v1/models/${id}`, { timeout: 10_000 }).catch(() => undefined);
    if (m?.body.task === "chat") message = `${model} is a chat model: use chat() or client().chat.completions, not run()`;
  }
  throw new HubError(error?.code ?? "protocol", message, r);
}

export { OpenAI };
export default { baseURL, client, pathOf, chat, imagePart, imagePartFromFile, run, HubError };
