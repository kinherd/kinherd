// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import dev.kinherd.app.chat.ChatModels;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.security.MessageDigest;
import java.security.SecureRandom;
import java.util.Map;
import java.util.regex.Pattern;

import fi.iki.elonen.NanoHTTPD;

/**
 * The on-device chat endpoint for {@code kinherd-node gates} and local tests: OpenAI-style {@code GET /v1/models} and
 * {@code POST /v1/chat/completions} on <b>127.0.0.1 only</b> (reach it with {@code adb forward}), running only while
 * {@code "chatEngine": true}. Every request needs {@code Authorization: Bearer <token>}; the token is random per
 * install, in {@link #TOKEN_FILE} of the app's private files directory, and compared in constant time. Bodies are at
 * most {@link #MAX_BODY} bytes with a Content-Length. One request at a time: a second one gets 503 {@code busy}.
 * {@code "stream": true} is answered as server-sent events in one piece (the engine does not stream to callers yet).
 */
public final class LocalChatEndpoint extends NanoHTTPD {
    public static final String HOST = "127.0.0.1";
    public static final String TOKEN_FILE = "chat-endpoint.token";
    static final int MAX_BODY = 4 * 1024 * 1024;
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    /** An answer of {@link #handle}. */
    static final class Reply {
        final int status;
        final String contentType, body;
        final int retryAfter;
        Reply(int status, String contentType, String body, int retryAfter) {
            this.status = status; this.contentType = contentType; this.body = body; this.retryAfter = retryAfter;
        }
    }

    private final ChatHost host;
    private final byte[] token;

    LocalChatEndpoint(ChatHost host, int port, String token) {
        super(HOST, port);
        this.host = host;
        this.token = ("Bearer " + token).getBytes(StandardCharsets.UTF_8);
    }

    /** Starts the endpoint on 127.0.0.1:{@code port} with the install's token (created on first use). */
    static LocalChatEndpoint start(ChatHost host, int port, File privateDir) throws IOException {
        LocalChatEndpoint ep = new LocalChatEndpoint(host, port, token(privateDir));
        ep.start(NanoHTTPD.SOCKET_READ_TIMEOUT, true);
        return ep;
    }

    /** The bearer token in {@code dir/chat-endpoint.token}: read, or created (32 random bytes, hex, owner-only). */
    static String token(File dir) throws IOException {
        File f = new File(dir, TOKEN_FILE);
        if (f.isFile()) {
            String t = new String(Files.readAllBytes(f.toPath()), StandardCharsets.US_ASCII).trim();
            if (HEX64.matcher(t).matches()) return t;
        }
        byte[] b = new byte[32];
        new SecureRandom().nextBytes(b);
        StringBuilder sb = new StringBuilder(64);
        for (byte x : b) sb.append(Character.forDigit((x >> 4) & 0xf, 16)).append(Character.forDigit(x & 0xf, 16));
        String t = sb.toString();
        File tmp = new File(dir, TOKEN_FILE + ".tmp");
        Files.write(tmp.toPath(), (t + "\n").getBytes(StandardCharsets.US_ASCII));
        tmp.setReadable(false, false); tmp.setReadable(true, true);
        tmp.setWritable(false, false); tmp.setWritable(true, true);
        if (!tmp.renameTo(f)) throw new IOException("cannot write " + f);
        return t;
    }

    @Override protected boolean useGzipWhenAccepted(Response r) { return false; }

    @Override public Response serve(IHTTPSession s) {
        Reply r;
        try {
            String ip = s.getRemoteIpAddress();
            r = ip != null && (ip.equals("127.0.0.1") || ip.equals("::1") || ip.equals("0:0:0:0:0:0:0:1"))
                    ? handle(s.getMethod().name(), s.getUri(), s.getHeaders(), s.getInputStream())
                    : err(403, "forbidden", "loopback only", 0);
        } catch (RuntimeException e) {
            r = err(500, "internal", e.getClass().getSimpleName(), 0);
        }
        Response out = newFixedLengthResponse(status(r.status), r.contentType, r.body);
        out.addHeader("Cache-Control", "no-store");
        if (r.retryAfter > 0) out.addHeader("Retry-After", String.valueOf(r.retryAfter));
        if (r.status >= 400) out.closeConnection(true);
        return out;
    }

    /** The request handling, without the socket. {@code headers} have lower-case names (as NanoHTTPD gives them). */
    Reply handle(String method, String path, Map<String, String> headers, InputStream body) {
        String auth = headers.get("authorization");
        if (auth == null || !MessageDigest.isEqual(token, auth.trim().getBytes(StandardCharsets.UTF_8)))
            return err(401, "unauthorized", "missing or wrong bearer token", 0);
        if ("/v1/models".equals(path)) {
            if (!"GET".equals(method)) return err(405, "method_not_allowed", "GET only", 0);
            return new Reply(200, "application/json", modelList(), 0);
        }
        if (!"/v1/chat/completions".equals(path)) return err(404, "not_found", "not found", 0);
        if (!"POST".equals(method)) return err(405, "method_not_allowed", "POST only", 0);
        long len;
        try { len = Long.parseLong(headers.getOrDefault("content-length", "-1").trim()); } catch (NumberFormatException e) { len = -1; }
        if (len < 1) return err(411, "length_required", "a body with a Content-Length is required", 0);
        if (len > MAX_BODY) return err(413, "payload_too_large", "body larger than " + MAX_BODY + " bytes", 0);
        byte[] b = new byte[(int) len];
        try {
            int off = 0;
            for (int n; off < b.length && (n = body.read(b, off, b.length - off)) > 0; ) off += n;
            if (off < b.length) return err(400, "bad_request", "body shorter than its Content-Length", 0);
        } catch (IOException e) {
            return err(400, "bad_request", "cannot read the body", 0);
        }
        String model;
        boolean stream;
        try {
            JSONObject o = new JSONObject(new String(b, StandardCharsets.UTF_8));
            model = o.optString("model", "");
            stream = o.optBoolean("stream", false);
        } catch (JSONException e) {
            return err(400, "bad_request", "body must be a JSON object", 0);
        }
        java.util.List<String> ids = host.ids();
        if (model.isEmpty() && ids.size() == 1) model = ids.get(0);
        if (!host.has(model)) return err(404, "model_not_found", "no chat model \"" + model + "\" here", 0);
        ChatModels.Result res = host.run(model, b, false);
        if (res.status != 200) return new Reply(res.status, "application/json", res.json, res.retryAfter);
        return stream ? new Reply(200, "text/event-stream", onePieceStream(res.json), 0) : new Reply(200, "application/json", res.json, 0);
    }

    private String modelList() {
        JSONArray data = new JSONArray();
        try {
            JSONArray ms = host.models();
            for (int i = 0; i < ms.length(); i++) {
                JSONObject m = ms.getJSONObject(i);
                data.put(new JSONObject().put("id", m.getString("id")).put("object", "model").put("owned_by", "kinherd")
                        .put("state", m.getString("state")));
            }
            return new JSONObject().put("object", "list").put("data", data).toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** A chat.completion as server-sent events: one chunk with the whole message, a usage chunk, then [DONE]. */
    static String onePieceStream(String completion) {
        try {
            JSONObject c = new JSONObject(completion);
            JSONObject choice = c.getJSONArray("choices").getJSONObject(0);
            JSONObject msg = choice.getJSONObject("message");
            JSONObject delta = new JSONObject().put("role", "assistant");
            for (String k : new String[]{"content", "reasoning_content", "tool_calls"}) if (msg.has(k) && !msg.isNull(k)) delta.put(k, msg.get(k));
            if (delta.has("tool_calls")) {
                JSONArray tcs = delta.getJSONArray("tool_calls");
                for (int i = 0; i < tcs.length(); i++) tcs.getJSONObject(i).put("index", i);
            }
            JSONObject base = new JSONObject().put("id", c.optString("id")).put("object", "chat.completion.chunk")
                    .put("created", c.optLong("created")).put("model", c.optString("model"));
            JSONObject one = new JSONObject(base.toString()).put("choices", new JSONArray().put(new JSONObject().put("index", 0)
                    .put("delta", delta).put("finish_reason", choice.opt("finish_reason"))));
            JSONObject usage = new JSONObject(base.toString()).put("choices", new JSONArray()).put("usage", c.optJSONObject("usage"));
            return "data: " + one + "\n\ndata: " + usage + "\n\ndata: [DONE]\n\n";
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    private static Reply err(int status, String code, String message, int retryAfter) {
        ChatModels.Result r = ChatHost.error(status, code, message, retryAfter);
        return new Reply(status, "application/json", r.json, retryAfter);
    }

    private static Response.IStatus status(int code) {
        for (Response.Status st : Response.Status.values()) if (st.getRequestStatus() == code) return st;
        return new Response.IStatus() {
            @Override public String getDescription() { return code + " Error"; }
            @Override public int getRequestStatus() { return code; }
        };
    }
}
