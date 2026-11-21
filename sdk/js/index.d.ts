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
};
export default _default;
