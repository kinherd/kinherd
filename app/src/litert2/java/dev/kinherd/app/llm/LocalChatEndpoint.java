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
 * endpoint start (a new one each time the endpoint starts; removed when the port cannot be bound, so a token never
 * goes to an app squatting on the port), in {@link #TOKEN_FILE} of the app's private files directory (owner-only),
 * and compared in constant time. Bodies are at most {@link #MAX_BODY} bytes with a Content-Length. At most
 * {@link #MAX_CONNECTIONS} connections at once (more are closed at once), each with one request whose headers and
 * body must arrive within {@link #READ_DEADLINE_MS}. One request at a time: a second one gets 503 {@code busy}.
 * {@code "stream": true} is answered as server-sent events while the engine generates (chunked transfer), one
 * {@code chat.completion.chunk} per event, then a usage chunk when {@code stream_options.include_usage} asks for it, then
 * {@code [DONE]}. A refusal before the first chunk (busy, loading, a bad body) is a plain HTTP error; a failure after
 * it ends the stream with an error event and no {@code [DONE]}. A client that goes away cancels the answer, also
 * before the first chunk (prefill): the connection is watched for its end while the engine runs, so a client that
 * half-closes its side after the request counts as gone.
 */
public final class LocalChatEndpoint extends NanoHTTPD {
    public static final String HOST = "127.0.0.1";
    public static final String TOKEN_FILE = "chat-endpoint.token";
    static final int MAX_BODY = 4 * 1024 * 1024;
    static final int MAX_CONNECTIONS = 4;
    static final long READ_DEADLINE_MS = 10_000;
    private static final Pattern HEX64 = Pattern.compile("[0-9a-f]{64}");

    /** An answer of {@link #handle}: a whole body, or (a stream) server-sent events read from {@link #events}. */
    static final class Reply {
        final int status;
        final String contentType, body;
        final int retryAfter;
        final EventStream events;
        Reply(int status, String contentType, String body, int retryAfter) { this(status, contentType, body, retryAfter, null); }
        Reply(int status, String contentType, String body, int retryAfter, EventStream events) {
            this.status = status; this.contentType = contentType; this.body = body; this.retryAfter = retryAfter; this.events = events;
        }
    }

    private final ChatHost host;
    private final byte[] token;

    LocalChatEndpoint(ChatHost host, int port, String token) { this(host, port, token, MAX_CONNECTIONS, READ_DEADLINE_MS); }

    LocalChatEndpoint(ChatHost host, int port, String token, int maxConnections, long readDeadlineMs) {
        super(HOST, port);
        this.host = host;
        this.token = ("Bearer " + token).getBytes(StandardCharsets.UTF_8);
        setAsyncRunner(runner = new BoundedRunner(maxConnections, readDeadlineMs));
    }

    final BoundedRunner runner;

    /**
     * Starts the endpoint on 127.0.0.1:{@code port} with a new token, written to the token file only once the port is
     * bound. If the port is taken, the old token file is removed too and the IOException says "port N in use".
     */
    static LocalChatEndpoint start(ChatHost host, int port, File privateDir) throws IOException {
        String t = newToken();
        File f = new File(privateDir, TOKEN_FILE);
        LocalChatEndpoint ep = new LocalChatEndpoint(host, port, t);
        try {
            ep.start(5_000, true);
        } catch (IOException e) {
            Files.deleteIfExists(f.toPath());
            throw new IOException("port " + port + " in use", e);
        }
        try {
            writeToken(privateDir, t);
        } catch (IOException e) {
            ep.stop();
            Files.deleteIfExists(f.toPath());
            throw e;
        }
        return ep;
    }

    /** The token file's content, or null (tests; the owner reads it with run-as). */
    static String readToken(File dir) throws IOException {
        File f = new File(dir, TOKEN_FILE);
        if (!f.isFile()) return null;
        String t = new String(Files.readAllBytes(f.toPath()), StandardCharsets.US_ASCII).trim();
        return HEX64.matcher(t).matches() ? t : null;
    }

    static String newToken() {
        byte[] b = new byte[32];
        new SecureRandom().nextBytes(b);
        StringBuilder sb = new StringBuilder(64);
        for (byte x : b) sb.append(Character.forDigit((x >> 4) & 0xf, 16)).append(Character.forDigit(x & 0xf, 16));
        return sb.toString();
    }

    /** Writes {@code t} to {@code dir/chat-endpoint.token}, mode 0600 (created owner-only, then moved into place). */
    static void writeToken(File dir, String t) throws IOException {
        File f = new File(dir, TOKEN_FILE), tmp = new File(dir, TOKEN_FILE + ".tmp");
        Files.deleteIfExists(tmp.toPath());
        java.nio.file.attribute.FileAttribute<?> mode = java.nio.file.attribute.PosixFilePermissions.asFileAttribute(
                java.nio.file.attribute.PosixFilePermissions.fromString("rw-------"));
        try { Files.createFile(tmp.toPath(), mode); }
        catch (UnsupportedOperationException e) { Files.createFile(tmp.toPath()); tmp.setReadable(false, false); tmp.setReadable(true, true); }
        Files.write(tmp.toPath(), (t + "\n").getBytes(StandardCharsets.US_ASCII));
        Files.move(tmp.toPath(), f.toPath(), java.nio.file.StandardCopyOption.REPLACE_EXISTING, java.nio.file.StandardCopyOption.ATOMIC_MOVE);
    }

    /**
     * NanoHTTPD's runner with a bound: at most {@code max} connections at once (more are closed at once), and a
     * connection that has not delivered its request (headers and body) within {@code deadlineMs} is closed.
     */
    static final class BoundedRunner implements AsyncRunner {
        private static final ThreadLocal<java.util.concurrent.ScheduledFuture<?>> DEADLINE = new ThreadLocal<>();
        private final int max;
        private final long deadlineMs;
        private final java.util.Set<ClientHandler> running = new java.util.HashSet<>();
        private final java.util.concurrent.ScheduledExecutorService timer = java.util.concurrent.Executors.newSingleThreadScheduledExecutor(r -> {
            Thread t = new Thread(r, "chat-endpoint-deadline"); t.setDaemon(true); return t;
        });

        BoundedRunner(int max, long deadlineMs) { this.max = max; this.deadlineMs = deadlineMs; }

        @Override public void exec(ClientHandler h) {
            java.util.concurrent.ScheduledFuture<?> deadline;
            synchronized (this) {
                if (timer.isShutdown() || running.size() >= max) { h.close(); return; }
                running.add(h);
                deadline = timer.schedule(h::close, deadlineMs, java.util.concurrent.TimeUnit.MILLISECONDS);
            }
            Thread t = new Thread(() -> {
                DEADLINE.set(deadline);
                try { h.run(); }
                finally { requestRead(); synchronized (this) { running.remove(h); } }
            }, "chat-endpoint");
            t.setDaemon(true);
            t.start();
        }

        @Override public synchronized void closed(ClientHandler h) { running.remove(h); }

        /** The endpoint stops: no more connections, and the timer's thread ends. */
        @Override public void closeAll() {
            java.util.List<ClientHandler> all;
            synchronized (this) {
                timer.shutdownNow();
                all = new java.util.ArrayList<>(running);
            }
            for (ClientHandler h : all) h.close();
        }

        synchronized int open() { return running.size(); }

        /** The request has been read: the read deadline no longer applies (generation may take minutes). */
        static void requestRead() {
            java.util.concurrent.ScheduledFuture<?> f = DEADLINE.get();
            if (f != null) { f.cancel(false); DEADLINE.remove(); }
        }
    }

    @Override protected boolean useGzipWhenAccepted(Response r) { return false; }

    /** Each token is its own small write: send it at once. */
    @Override protected ClientHandler createClientHandler(java.net.Socket s, InputStream in) {
        try { s.setTcpNoDelay(true); } catch (java.net.SocketException ignored) {} // slower, not broken
        return super.createClientHandler(s, in);
    }

    @Override public Response serve(IHTTPSession s) {
        Reply r;
        try {
            String ip = s.getRemoteIpAddress();
            r = ip != null && (ip.equals("127.0.0.1") || ip.equals("::1") || ip.equals("0:0:0:0:0:0:0:1"))
                    ? handle(s.getMethod().name(), s.getUri(), s.getHeaders(), s.getInputStream(), true)
                    : err(403, "forbidden", "loopback only", 0);
        } catch (Throwable e) { // StackOverflowError and the like: a bad request never takes the process down
            r = err(500, "internal", e.getClass().getSimpleName(), 0);
        }
        Response out = r.events != null ? newChunkedResponse(status(r.status), r.contentType, r.events)
                : newFixedLengthResponse(status(r.status), r.contentType, r.body);
        out.addHeader("Cache-Control", "no-store");
        if (r.retryAfter > 0) out.addHeader("Retry-After", String.valueOf(r.retryAfter));
        out.closeConnection(true); // one request per connection: the read deadline covers all of it
        return out;
    }

    /** The request handling, without the socket. {@code headers} have lower-case names (as NanoHTTPD gives them). */
    Reply handle(String method, String path, Map<String, String> headers, InputStream body) { return handle(method, path, headers, body, false); }

    /**
     * {@code watch}: {@code body} is the client's connection, read on after the request until it ends; its end
     * cancels the answer (a client that leaves during prefill, before any chunk could fail to reach it).
     */
    Reply handle(String method, String path, Map<String, String> headers, InputStream body, boolean watch) {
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
        BoundedRunner.requestRead();
        String model;
        boolean stream, includeUsage;
        try {
            JSONObject o = new JSONObject(new String(b, StandardCharsets.UTF_8));
            model = o.optString("model", "");
            stream = o.optBoolean("stream", false);
            JSONObject so = o.optJSONObject("stream_options");
            includeUsage = so != null && so.optBoolean("include_usage", false);
        } catch (JSONException e) {
            return err(400, "bad_request", "body must be a JSON object", 0);
        }
        java.util.List<String> ids = host.ids();
        if (model.isEmpty() && ids.size() == 1) model = ids.get(0);
        if (!host.has(model)) return err(404, "model_not_found", "no chat model \"" + model + "\" here", 0);
        if (stream) return streamed(model, b, includeUsage, watch ? body : null);
        ChatModels.Job job = watch ? new ChatModels.Job(null) : null;
        Watch w = watch ? Watch.start(body, job) : null;
        ChatModels.Result res;
        try { res = host.run(model, b, false, job); }
        finally { if (w != null) w.done(); }
        if (res.status != 200) return new Reply(res.status, "application/json", res.json, res.retryAfter);
        return new Reply(200, "application/json", res.json, 0);
    }

    /**
     * Reads the client's connection after its request until it ends (end of stream or a reset), then cancels the
     * job. One request per connection, so nothing more is expected; extra bytes are dropped. The socket's read
     * timeout only makes it look again. {@link #done} (the run returned) stops it without a cancel.
     */
    static final class Watch implements Runnable {
        private final InputStream in;
        private final ChatModels.Job job;
        private volatile boolean done;

        private Watch(InputStream in, ChatModels.Job job) { this.in = in; this.job = job; }

        static Watch start(InputStream in, ChatModels.Job job) {
            Watch w = new Watch(in, job);
            Thread t = new Thread(w, "chat-endpoint-watch");
            t.setDaemon(true);
            t.start();
            return w;
        }

        void done() { done = true; }

        @Override public void run() {
            byte[] buf = new byte[512];
            try {
                while (!done) {
                    try { if (in.read(buf) < 0) break; }
                    catch (java.net.SocketTimeoutException again) { /* still connected */ }
                }
            } catch (IOException gone) { /* reset or closed */ }
            if (!done) job.cancel();
        }
    }

    /**
     * {@code "stream": true}: the engine runs on its own thread and feeds an {@link EventStream}; this waits for the
     * first chunk (or the answer), so a refusal before any chunk is still a plain HTTP error with its status.
     */
    private Reply streamed(String model, byte[] body, boolean includeUsage, InputStream conn) {
        EventStream ev = new EventStream(includeUsage);
        ChatModels.Job job = new ChatModels.Job(ev::chunk);
        ev.job = job;
        Watch w = conn == null ? null : Watch.start(conn, job);
        Thread t = new Thread(() -> {
            ChatModels.Result r;
            try { r = host.run(model, body, false, job); }
            catch (Throwable e) { r = ChatHost.error(500, "internal", e.getClass().getSimpleName(), 0); }
            finally { if (w != null) w.done(); }
            ev.finish(r);
        }, "chat-endpoint-stream");
        t.setDaemon(true);
        t.start();
        ChatModels.Result early = ev.awaitStart();
        if (early != null) return new Reply(early.status, "application/json", early.json, early.retryAfter);
        return new Reply(200, "text/event-stream", null, 0, ev);
    }

    /** Most bytes of events waiting for a slow client; beyond that the answer is cancelled. */
    static final int MAX_PENDING_EVENTS = 8 * 1024 * 1024;

    /**
     * Server-sent events as an InputStream for NanoHTTPD's chunked response: the engine thread adds events
     * ({@link #chunk}, {@link #finish}), the connection thread reads them as they come. Closing it (the client went
     * away, NanoHTTPD closes the body after a failed write) cancels the answer.
     */
    static final class EventStream extends InputStream {
        private static final byte[] END = new byte[0];
        private final java.util.concurrent.LinkedBlockingQueue<byte[]> queue = new java.util.concurrent.LinkedBlockingQueue<>();
        private final java.util.concurrent.CountDownLatch started = new java.util.concurrent.CountDownLatch(1);
        private final java.util.concurrent.atomic.AtomicLong pending = new java.util.concurrent.atomic.AtomicLong();
        private final boolean includeUsage;
        volatile ChatModels.Job job;
        private volatile boolean chunked, closed;
        private volatile ChatModels.Result early;
        private byte[] cur;
        private int pos;

        EventStream(boolean includeUsage) { this.includeUsage = includeUsage; }

        /** One chat.completion.chunk from the engine; false (cancel) once the client is gone or too far behind. */
        boolean chunk(String json) {
            if (closed) return false;
            if (pending.get() > MAX_PENDING_EVENTS) return false;
            add("data: " + json + "\n\n");
            chunked = true;
            started.countDown();
            return true;
        }

        /** The run's answer: usage chunk (when asked) and [DONE] after a 200, an error event after a failed stream. */
        void finish(ChatModels.Result r) {
            if (!chunked) {
                if (r.status != 200) { early = r; started.countDown(); queue.add(END); return; }
                add(onePieceEvents(r.json)); // an engine that answered without chunks
            }
            if (r.status == 200) {
                if (includeUsage) add("data: " + usageChunk(r.json) + "\n\n");
                add("data: [DONE]\n\n");
            } else {
                add("data: " + r.json + "\n\n"); // {"error":{…}}, then the stream ends without [DONE]
            }
            queue.add(END);
            started.countDown();
        }

        /** Waits for the first event; returns the run's error answer when it failed before any chunk, else null. */
        ChatModels.Result awaitStart() {
            try { started.await(); } catch (InterruptedException e) { Thread.currentThread().interrupt(); close(); return ChatHost.cancelled(); }
            return early;
        }

        private void add(String event) {
            byte[] b = event.getBytes(StandardCharsets.UTF_8);
            pending.addAndGet(b.length);
            queue.add(b);
        }

        @Override public int read() throws IOException {
            byte[] one = new byte[1];
            int n = read(one, 0, 1);
            return n < 0 ? -1 : one[0] & 0xff;
        }

        /** Returns what one event holds (never waits to fill {@code len}), -1 at the end or once closed. */
        @Override public int read(byte[] b, int off, int len) throws IOException {
            if (len == 0) return 0;
            while (cur == null || pos >= cur.length) {
                if (closed) return -1;
                try { cur = queue.take(); } catch (InterruptedException e) { Thread.currentThread().interrupt(); close(); return -1; }
                pos = 0;
                if (cur == END) { queue.add(END); return -1; }
                pending.addAndGet(-cur.length);
            }
            int n = Math.min(len, cur.length - pos);
            System.arraycopy(cur, pos, b, off, n);
            pos += n;
            return n;
        }

        @Override public void close() {
            if (closed) return;
            closed = true;
            ChatModels.Job j = job;
            if (j != null) j.cancel();
        }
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

    /** The usage chunk of a stream ({@code choices: []}, {@code usage}) for a chat.completion. */
    static String usageChunk(String completion) {
        try {
            JSONObject c = new JSONObject(completion);
            return new JSONObject().put("id", c.optString("id")).put("object", "chat.completion.chunk").put("created", c.optLong("created"))
                    .put("model", c.optString("model")).put("choices", new JSONArray()).put("usage", c.optJSONObject("usage")).toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** A chat.completion as one server-sent event with the whole message (an answer that came without chunks). */
    static String onePieceEvents(String completion) {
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
            return "data: " + one + "\n\n";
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
