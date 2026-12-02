// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.Base64;
import java.util.Iterator;
import java.util.Locale;
import java.util.Set;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;

/**
 * Maps the chat completion body the hub relays (docs/NODE_PROTOCOL.md "Chat models and streaming": the client's
 * OpenAI request without {@code stream}) to the body {@link LlamaEngine#complete} takes, and the engine's answer to the
 * result frame's {@code usage}.
 *
 * <p>Only the fields below reach the engine; others are dropped (llama.cpp-specific knobs such as {@code grammar} or
 * {@code n_predict} stay out, as the hub does not send them either). {@code model} becomes this node's model id and
 * {@code max_tokens} is capped (and set when absent). Images, audio, {@code n > 1} and {@code logprobs} are refused
 * with 400: the engine has no projector and answers one choice.
 */
public final class ChatRequest {
    private ChatRequest() {}

    static final Set<String> PASSED = Set.of("messages", "tools", "tool_choice", "parallel_tool_calls", "temperature", "top_p",
            "top_k", "min_p", "presence_penalty", "frequency_penalty", "repeat_penalty", "seed", "stop", "response_format",
            "reasoning_effort");
    private static final Set<String> ROLES = Set.of("system", "developer", "user", "assistant", "tool");
    /** Limits on what reaches the engine (also on the endpoint path, which the hub's own checks never see). */
    static final int MAX_DEPTH = 32, MAX_STOPS = 4, MAX_STOP_CHARS = 256, MAX_TOOLS = 128;
    static final int MAX_TOOLS_CHARS = 256 * 1024, MAX_FORMAT_CHARS = 64 * 1024;

    /** The engine body for {@code body} (UTF-8 JSON), or a 400 {@link LlamaException}. */
    public static String engineBody(byte[] body, String modelId, int maxTokensCap) throws LlamaException {
        return engineBody(body, modelId, maxTokensCap, null);
    }

    /** {@link #engineBody(byte[], String, int)}; {@code ticket[0]} gets the body's {@code cache_ticket} string, if any. */
    public static String engineBody(byte[] body, String modelId, int maxTokensCap, String[] ticket) throws LlamaException {
        if (depth(body) > MAX_DEPTH) throw bad("body: JSON nested deeper than " + MAX_DEPTH + " levels");
        JSONObject in;
        try { in = new JSONObject(new String(body, StandardCharsets.UTF_8)); }
        catch (JSONException e) { throw bad("body must be a JSON object"); }
        catch (StackOverflowError e) { throw bad("body: JSON nested too deeply"); }
        // org.json also reads single-quoted and unquoted text, which the byte scan above cannot follow: the parsed tree
        // decides (the engine gets it re-serialised as strict JSON of the same depth)
        if (treeDepth(in) > MAX_DEPTH) throw bad("body: JSON nested deeper than " + MAX_DEPTH + " levels");
        JSONObject out = new JSONObject();
        try {
            JSONArray msgs = in.optJSONArray("messages");
            if (msgs == null || msgs.length() == 0) throw bad("messages: required, a non-empty array");
            for (int i = 0; i < msgs.length(); i++) checkMessage(msgs.opt(i), i);
            for (Iterator<String> it = in.keys(); it.hasNext(); ) {
                String k = it.next();
                if (PASSED.contains(k) && !in.isNull(k)) out.put(k, in.get(k));
            }
            checkLimits(in);
            if (in.has("n") && !in.isNull("n") && in.optInt("n", 1) != 1) throw bad("n: only 1 is supported");
            if (in.optBoolean("logprobs", false)) throw bad("logprobs: not supported by this model");
            JSONObject kw = in.optJSONObject("chat_template_kwargs");
            if (kw != null && kw.has("enable_thinking")) {
                Object v = kw.get("enable_thinking");
                if (!(v instanceof Boolean)) throw bad("chat_template_kwargs.enable_thinking must be a boolean");
                out.put("chat_template_kwargs", new JSONObject().put("enable_thinking", v));
            }
            int max = maxTokens(in, "max_completion_tokens");
            if (max == 0) max = maxTokens(in, "max_tokens");
            out.put("max_tokens", max == 0 ? maxTokensCap : Math.min(max, maxTokensCap));
            out.put("model", modelId);
            if (ticket != null) { Object t = in.opt("cache_ticket"); ticket[0] = t instanceof String ? (String) t : null; }
        } catch (JSONException e) {
            throw bad("body: " + e.getMessage());
        }
        return out.toString();
    }

    /** The result frame's {@code usage} ({@code input_tokens} / {@code output_tokens}) from a chat.completion, or null. */
    public static JSONObject usage(String completionJson) {
        try {
            JSONObject u = new JSONObject(completionJson).optJSONObject("usage");
            if (u == null) return null;
            int in = u.optInt("prompt_tokens", -1), out = u.optInt("completion_tokens", -1);
            if (in < 0 || out < 0) return null;
            return new JSONObject().put("input_tokens", in).put("output_tokens", out);
        } catch (JSONException e) {
            return null;
        }
    }

    /**
     * The decode speed of a chat.completion ({@code timings.predicted_per_second}, llama-server style), or
     * {@code previous} when the answer has none (or generated nothing).
     */
    public static double decodeSpeed(String completionJson, double previous) {
        try {
            JSONObject t = new JSONObject(completionJson).optJSONObject("timings");
            double tps = t == null || t.optInt("predicted_n", 0) <= 0 ? Double.NaN : t.optDouble("predicted_per_second", Double.NaN);
            return Double.isNaN(tps) || Double.isInfinite(tps) || tps <= 0 ? previous : tps;
        } catch (JSONException e) {
            return previous;
        }
    }

    /** Nesting depth of the JSON text (brackets outside strings), counted before any parser recurses into it. */
    static int depth(byte[] b) {
        int d = 0, max = 0;
        boolean str = false, esc = false;
        for (byte c : b) {
            if (str) {
                if (esc) esc = false;
                else if (c == '\\') esc = true;
                else if (c == '"') str = false;
            } else if (c == '"') str = true;
            else if (c == '{' || c == '[') { if (++d > max) max = d; }
            else if (c == '}' || c == ']') d--;
        }
        return max;
    }

    /** Depth of a parsed JSON value, walked without recursion. */
    static int treeDepth(Object root) {
        java.util.ArrayDeque<Object[]> todo = new java.util.ArrayDeque<>();
        todo.push(new Object[]{root, 1});
        int max = 0;
        while (!todo.isEmpty()) {
            Object[] e = todo.pop();
            Object v = e[0];
            int d = (Integer) e[1];
            if (v instanceof JSONObject) {
                max = Math.max(max, d);
                if (d > MAX_DEPTH) return d;
                JSONObject o = (JSONObject) v;
                for (Iterator<String> it = o.keys(); it.hasNext(); ) todo.push(new Object[]{o.opt(it.next()), d + 1});
            } else if (v instanceof JSONArray) {
                max = Math.max(max, d);
                if (d > MAX_DEPTH) return d;
                JSONArray a = (JSONArray) v;
                for (int i = 0; i < a.length(); i++) todo.push(new Object[]{a.opt(i), d + 1});
            }
        }
        return max;
    }

    private static void checkLimits(JSONObject in) throws LlamaException {
        Object stop = in.opt("stop");
        if (stop instanceof String) {
            if (((String) stop).length() > MAX_STOP_CHARS) throw bad("stop: at most " + MAX_STOP_CHARS + " characters");
        } else if (stop instanceof JSONArray) {
            JSONArray a = (JSONArray) stop;
            if (a.length() > MAX_STOPS) throw bad("stop: at most " + MAX_STOPS + " strings");
            for (int i = 0; i < a.length(); i++) {
                Object s = a.opt(i);
                if (!(s instanceof String)) throw bad("stop[" + i + "]: must be a string");
                if (((String) s).length() > MAX_STOP_CHARS) throw bad("stop[" + i + "]: at most " + MAX_STOP_CHARS + " characters");
            }
        } else if (stop != null && stop != JSONObject.NULL) throw bad("stop: must be a string or a list of strings");
        Object rf = in.opt("response_format");
        if (rf != null && rf != JSONObject.NULL) {
            if (!(rf instanceof JSONObject)) throw bad("response_format: must be an object");
            if (rf.toString().length() > MAX_FORMAT_CHARS) throw bad("response_format: larger than " + MAX_FORMAT_CHARS + " characters");
        }
        Object tools = in.opt("tools");
        if (tools != null && tools != JSONObject.NULL) {
            if (!(tools instanceof JSONArray)) throw bad("tools: must be a list");
            if (((JSONArray) tools).length() > MAX_TOOLS) throw bad("tools: at most " + MAX_TOOLS);
            if (tools.toString().length() > MAX_TOOLS_CHARS) throw bad("tools: larger than " + MAX_TOOLS_CHARS + " characters");
        }
    }

    private static int maxTokens(JSONObject in, String key) throws LlamaException {
        if (!in.has(key) || in.isNull(key)) return 0;
        Object v = in.opt(key);
        if (!(v instanceof Number) || ((Number) v).doubleValue() != Math.floor(((Number) v).doubleValue()) || ((Number) v).longValue() < 1)
            throw bad(key + ": must be a positive integer");
        return (int) Math.min(Integer.MAX_VALUE, ((Number) v).longValue());
    }

    private static void checkMessage(Object o, int i) throws LlamaException {
        if (!(o instanceof JSONObject)) throw bad("messages[" + i + "]: must be an object");
        JSONObject m = (JSONObject) o;
        String role = m.optString("role", "");
        if (!ROLES.contains(role)) throw bad("messages[" + i + "].role: must be one of " + ROLES);
        Object content = m.opt("content");
        if (content instanceof JSONArray) {
            JSONArray parts = (JSONArray) content;
            for (int j = 0; j < parts.length(); j++) {
                JSONObject p = parts.optJSONObject(j);
                String type = p == null ? "" : p.optString("type", "");
                if (!"text".equals(type)) throw bad("messages[" + i + "].content[" + j + "]: only text parts are supported by this model (got \"" + type + "\")");
            }
        } else if (content != null && content != JSONObject.NULL && !(content instanceof String)) {
            throw bad("messages[" + i + "].content: must be a string or an array of text parts");
        }
    }

    /**
     * A sealed hub job's KV cache ticket (docs/LLM.md "KV cache between requests"): the phone returns one inside the
     * sealed answer ({@code cache_ticket}); a caller that sends it back inside its next sealed request reuses its own
     * previous prompt (e.g. the same facts block), which no other caller and not the hub can do. A ticket is 16
     * random bytes and an HMAC-SHA256 tag over them (first 16 bytes) with the engine's {@link #newTicketKey key},
     * base64url (43 characters): the phone keeps no list, and a ticket it did not issue (or one from before an engine
     * reload) is never accepted.
     */
    public static String newCacheTicket(byte[] key) {
        byte[] t = new byte[32];
        RANDOM.nextBytes(t);
        System.arraycopy(ticketTag(key, t), 0, t, 16, 16);
        return Base64.getUrlEncoder().withoutPadding().encodeToString(t);
    }

    /** True when {@code ticket} is one {@link #newCacheTicket(byte[])} made with {@code key}. */
    public static boolean validCacheTicket(byte[] key, String ticket) {
        if (key == null || ticket == null || !TICKET.matcher(ticket).matches()) return false;
        byte[] t;
        try { t = Base64.getUrlDecoder().decode(ticket); } catch (IllegalArgumentException e) { return false; }
        if (t.length != 32) return false;
        return MessageDigest.isEqual(java.util.Arrays.copyOfRange(t, 16, 32), ticketTag(key, t));
    }

    /** A new random ticket key (32 bytes). */
    public static byte[] newTicketKey() {
        byte[] k = new byte[32];
        RANDOM.nextBytes(k);
        return k;
    }

    private static byte[] ticketTag(byte[] key, byte[] ticket) {
        try {
            Mac mac = Mac.getInstance("HmacSHA256");
            mac.init(new SecretKeySpec(key, "HmacSHA256"));
            mac.update("kinherd-cache-ticket-v1\n".getBytes(StandardCharsets.UTF_8));
            mac.update(ticket, 0, 16);
            return java.util.Arrays.copyOf(mac.doFinal(), 16);
        } catch (java.security.GeneralSecurityException e) {
            throw new IllegalStateException("HmacSHA256", e);
        }
    }

    private static final java.util.regex.Pattern TICKET = java.util.regex.Pattern.compile("[A-Za-z0-9_-]{43}");
    private static final SecureRandom RANDOM = new SecureRandom();

    /** The chat.completion with {@code cache_ticket} added (unchanged when it is not a JSON object). */
    public static String withCacheTicket(String completionJson, String ticket) {
        try { return new JSONObject(completionJson).put("cache_ticket", ticket).toString(); }
        catch (JSONException e) { return completionJson; }
    }

    /**
     * One log line for a finished job, from the engine's timings only (never prompt or answer text): "hub, prompt 449
     * tok (cached 400, read 49 at 61.2 tok/s), first token 1.31 s, answer 120 tok at 9.1 tok/s, total 14.5 s" (with an
     * MTP drafter also ", drafts 50 of 80 taken"). For a
     * sealed job ({@code kind} "sealed") only the answer and the total: its prompt size and cache hits would tell
     * the owner about the caller's prompt. Null without timings.
     */
    public static String jobLine(String completionJson, String kind) {
        try {
            JSONObject o = new JSONObject(completionJson), t = o.optJSONObject("timings"), u = o.optJSONObject("usage");
            if (t == null || u == null) return null;
            if ("sealed".equals(kind))
                return String.format(Locale.ROOT, "sealed, answer %d tok at %.1f tok/s, total %.1f s",
                        t.optInt("predicted_n"), t.optDouble("predicted_per_second", 0), t.optDouble("total_ms", 0) / 1000);
            return String.format(Locale.ROOT, "%s, prompt %d tok (cached %d, read %d at %.1f tok/s), first token %.2f s, answer %d tok at %.1f tok/s, total %.1f s",
                    kind, u.optInt("prompt_tokens"), t.optInt("cache_n"), t.optInt("prompt_n"), t.optDouble("prompt_per_second", 0),
                    t.optDouble("ttft_ms", 0) / 1000, t.optInt("predicted_n"), t.optDouble("predicted_per_second", 0), t.optDouble("total_ms", 0) / 1000)
                    + (t.optInt("draft_n") > 0 ? String.format(Locale.ROOT, ", drafts %d of %d taken", t.optInt("draft_n_accepted"), t.optInt("draft_n")) : "");
        } catch (JSONException e) {
            return null;
        }
    }

    private static LlamaException bad(String msg) { return new LlamaException(400, "bad_request", msg); }
}
