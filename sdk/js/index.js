// SPDX-License-Identifier: Apache-2.0

// Thin helpers for calling a Kinherd hub with the official `openai` package: the base URL
// (<hub>/openai/v1), the key from the environment, inline images, and the X-AIGW-Path headers.
import OpenAI from "openai";

export const DEFAULT_HUB = "http://localhost:8080";
export const HEADER_PATH = "X-AIGW-Path"; // local | cloud
export const HEADER_PATH_DETAIL = "X-AIGW-Path-Detail"; // ipc | direct-lan | hub-lan | hub-public | direct-public | cloud-provider
export const HEADER_PATH_MISSING = "X-AIGW-Path-Missing"; // on a local-only refusal: client-lan, node-lan, no-cloud

/** $KINHERD_<name>, or $AIGW_<name>, its name before Kinherd. */
function env(name) {
  const e = (typeof process !== "undefined" && process.env) || {};
  return e["KINHERD_" + name] || e["AIGW_" + name];
}

/** The OpenAI base URL of a hub: `<hub>/openai/v1` (`hub` defaults to $KINHERD_HUB, then localhost:8080). */
export function baseURL(hub) {
  const h = (hub || env("HUB") || DEFAULT_HUB).replace(/\/+$/, "");
  return h.endsWith("/openai/v1") ? h : h + "/openai/v1";
}

function needKey(key) {
  const k = key || env("KEY");
  if (!k) throw new Error("no client key: pass { key } or set KINHERD_KEY, formerly AIGW_KEY (a hub client key, sk-aigw-…)");
  return k;
}

/** An `OpenAI` client for the hub. Other options go to the OpenAI constructor. */
export function client({ hub, key, ...options } = {}) {
  return new OpenAI({ baseURL: baseURL(hub), apiKey: needKey(key), ...options });
}

/**
 * How the hub served a request: `{ path: "local" | "cloud" | "", detail, missing: [], local }`. Takes a fetch
 * `Response`, `Headers`, an `OpenAI.APIError` (its `headers`), or a plain headers object.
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

/** imagePart for a file (Node.js). */
export async function imagePartFromFile(file, mime) {
  const { readFile } = await import("node:fs/promises");
  const ext = (String(file).match(/\.[^./]+$/) || [""])[0].toLowerCase();
  return imagePart(await readFile(file), mime || MIME[ext] || "image/jpeg");
}

export { OpenAI };
export default { baseURL, client, pathOf, chat, imagePart, imagePartFromFile };
