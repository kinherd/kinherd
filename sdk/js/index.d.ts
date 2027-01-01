// SPDX-License-Identifier: Apache-2.0

import OpenAI, { type ClientOptions } from "openai";
import type { ChatCompletion, ChatCompletionCreateParamsNonStreaming, ChatCompletionMessageParam } from "openai/resources/chat/completions";

export declare const DEFAULT_HUB: string;
export declare const HEADER_PATH: "X-AIGW-Path";
export declare const HEADER_PATH_DETAIL: "X-AIGW-Path-Detail";
export declare const HEADER_PATH_MISSING: "X-AIGW-Path-Missing";

export interface Path {
  /** "local", "cloud", or "" when the request ran nowhere */
  path: string;
  /** e.g. "hub-lan", "hub-public", "cloud-provider" */
  detail: string;
  /** what a local-only key lacked: "client-lan", "node-lan", "no-cloud" */
  missing: string[];
  local: boolean;
}

export declare function baseURL(hub?: string): string;
export declare function client(options?: { hub?: string; key?: string } & Omit<ClientOptions, "baseURL" | "apiKey">): OpenAI;
export declare function pathOf(x: Response | Headers | { headers?: unknown } | Record<string, string> | undefined): Path;
export declare function chat(
  c: OpenAI,
  model: string,
  messages: string | ChatCompletionMessageParam[],
  params?: Omit<ChatCompletionCreateParamsNonStreaming, "model" | "messages">,
): Promise<{ completion: ChatCompletion; path: Path }>;
/** The hub refused a request, or gave no usable answer. */
export declare class HubError extends Error {
  constructor(code: string, message: string, options?: { status?: number; headers?: Headers; cause?: unknown });
  /** the hub's error code, or `unavailable`, `outcome_unknown` (it may have run), `protocol` */
  code: string;
  /** the HTTP status, 0 without an answer */
  status: number;
  headers: Headers;
}
export interface RunResult {
  /** of a classifier, best first */
  labels?: { label: string; score: number }[];
  /** of an embedding model */
  embedding?: number[];
  /** the whole JSON answer: model, output, backend, ms, servedBy, timings, … */
  raw: Record<string, any>;
  path: Path;
}
/** An image or embedding model on the hub's native API. `input`: image bytes, a file path (Node.js), or `{ text }`. */
export declare function run(
  model: string,
  input: Uint8Array | string | { text: string },
  options?: { hub?: string; key?: string; timeout?: number },
): Promise<RunResult>;
export declare function imagePart(bytes: Uint8Array, mime?: string): { type: "image_url"; image_url: { url: string } };
export declare function imagePartFromFile(file: string, mime?: string): Promise<{ type: "image_url"; image_url: { url: string } }>;
export { OpenAI };
declare const _default: {
  baseURL: typeof baseURL;
  client: typeof client;
  pathOf: typeof pathOf;
  chat: typeof chat;
  imagePart: typeof imagePart;
  imagePartFromFile: typeof imagePartFromFile;
  run: typeof run;
  HubError: typeof HubError;
};
export default _default;
