// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.chat.ChatPackageTest;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.ByteArrayInputStream;
import java.io.File;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.ServerSocket;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;

public class LocalChatEndpointTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    final ChatHostTest.FakeEngine engine = new ChatHostTest.FakeEngine();
    ChatHost host;
    LocalChatEndpoint ep;
    String token;

    @Before public void setUp() throws Exception {
        host = new ChatHost(List.of(ChatHostTest.pkg(ChatPackageTest.chat())), new ChatModels.Options(1, 0, tmp.getRoot(), 60), s -> {}, (p, c) -> engine);
        host.load();
        host.awaitLoaded(5000);
        token = LocalChatEndpoint.newToken();
        ep = new LocalChatEndpoint(host, 0, token);
    }

    @After public void tearDown() { ep.stop(); host.close(); }

    LocalChatEndpoint.Reply call(String method, String path, String auth, String body) {
        Map<String, String> h = new HashMap<>();
        if (auth != null) h.put("authorization", auth);
        byte[] b = body == null ? new byte[0] : body.getBytes(StandardCharsets.UTF_8);
        if (body != null) h.put("content-length", String.valueOf(b.length));
        return ep.handle(method, path, h, new ByteArrayInputStream(b));
    }

    static final String CHAT = "{\"model\":\"gemma-4-e4b-it\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}";

    static int freePort() throws Exception { try (ServerSocket s = new ServerSocket(0)) { return s.getLocalPort(); } }

    @Test public void tokenRotatesOnEveryStartAndGoesWhenThePortIsTaken() throws Exception {
        int port = freePort();
        LocalChatEndpoint a = LocalChatEndpoint.start(host, port, tmp.getRoot());
        String t1 = LocalChatEndpoint.readToken(tmp.getRoot());
        a.stop();
        LocalChatEndpoint b = LocalChatEndpoint.start(host, port, tmp.getRoot());
        String t2 = LocalChatEndpoint.readToken(tmp.getRoot());
        b.stop();
        assertTrue(t1.matches("[0-9a-f]{64}"));
        assertNotEquals("a new token on every start", t1, t2);
        File f = new File(tmp.getRoot(), LocalChatEndpoint.TOKEN_FILE);
        assertEquals("rw-------", java.nio.file.attribute.PosixFilePermissions.toString(Files.getPosixFilePermissions(f.toPath())));
        try (ServerSocket squatter = new ServerSocket(port, 1, java.net.InetAddress.getByName("127.0.0.1"))) {
            try {
                LocalChatEndpoint.start(host, port, tmp.getRoot()).stop();
                org.junit.Assert.fail("started on a taken port");
            } catch (java.io.IOException e) {
                assertEquals("port " + port + " in use", e.getMessage());
            }
            assertTrue("the old token is not left for the squatter", !f.exists());
        }
    }

    @Test public void boundedConnectionsAndAReadDeadline() throws Exception {
        int port = freePort();
        LocalChatEndpoint live = new LocalChatEndpoint(host, port, token, 2, 300);
        live.start(5000, true);
        List<java.net.Socket> idle = new java.util.ArrayList<>();
        try {
            for (int i = 0; i < 2; i++) {
                java.net.Socket s = new java.net.Socket("127.0.0.1", port);
                s.getOutputStream().write("GET /v1/models HTTP/1.1\r\n".getBytes(StandardCharsets.US_ASCII)); // headers never finish
                idle.add(s);
            }
            long end = System.currentTimeMillis() + 2000;
            while (live.runner.open() < 2 && System.currentTimeMillis() < end) Thread.sleep(5);
            assertEquals(2, live.runner.open());
            try (java.net.Socket third = new java.net.Socket("127.0.0.1", port)) {
                third.setSoTimeout(2000);
                assertEquals("a connection beyond the cap is closed at once", -1, third.getInputStream().read());
            }
            for (java.net.Socket s : idle) {
                s.setSoTimeout(3000);
                long t0 = System.currentTimeMillis();
                int r;
                try { r = s.getInputStream().read(); } catch (java.net.SocketException reset) { r = -1; }
                assertEquals("a slow request is closed at the deadline", -1, r);
                assertTrue(System.currentTimeMillis() - t0 < 2500);
            }
            end = System.currentTimeMillis() + 2000;
            while (live.runner.open() > 0 && System.currentTimeMillis() < end) Thread.sleep(5);
            assertEquals(0, live.runner.open());
            // and a normal request still gets through afterwards
            HttpURLConnection c = (HttpURLConnection) new URL("http://127.0.0.1:" + port + "/v1/models").openConnection();
            c.setRequestProperty("Authorization", "Bearer " + token);
            assertEquals(200, c.getResponseCode());
        } finally {
            for (java.net.Socket s : idle) s.close();
            live.stop();
        }
    }

    @Test public void refusesWithoutOrWithAWrongToken() throws Exception {
        assertEquals(401, call("GET", "/v1/models", null, null).status);
        assertEquals(401, call("GET", "/v1/models", "Bearer " + "0".repeat(64), null).status);
        assertEquals(401, call("GET", "/v1/models", token, null).status);                // no "Bearer "
        assertEquals(401, call("POST", "/v1/chat/completions", "Bearer " + token.substring(1), CHAT).status);
        assertTrue(engine.requests.isEmpty());
    }

    @Test public void modelsAndChatWithTheToken() throws Exception {
        LocalChatEndpoint.Reply m = call("GET", "/v1/models", "Bearer " + token, null);
        assertEquals(200, m.status);
        assertEquals("gemma-4-e4b-it", new JSONObject(m.body).getJSONArray("data").getJSONObject(0).getString("id"));
        LocalChatEndpoint.Reply r = call("POST", "/v1/chat/completions", "Bearer " + token, CHAT);
        assertEquals(200, r.status);
        assertEquals(9, new JSONObject(r.body).getJSONObject("usage").getInt("prompt_tokens"));
        // no model: the only one
        assertEquals(200, call("POST", "/v1/chat/completions", "Bearer " + token, "{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}").status);
        assertEquals(404, call("POST", "/v1/chat/completions", "Bearer " + token, "{\"model\":\"x\",\"messages\":[]}").status);
        assertEquals(404, call("GET", "/v1/other", "Bearer " + token, null).status);
        assertEquals(405, call("GET", "/v1/chat/completions", "Bearer " + token, null).status);
    }

    static String readAll(InputStream in) throws Exception {
        java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();
        byte[] b = new byte[7]; // small reads: the stream hands out at most one event's bytes per read
        for (int n; (n = in.read(b, 0, b.length)) >= 0; ) out.write(b, 0, n);
        return out.toString("UTF-8");
    }

    @Test public void streamSendsTheEngineChunksThenUsageAndDone() throws Exception {
        LocalChatEndpoint.Reply r = call("POST", "/v1/chat/completions", "Bearer " + token,
                "{\"stream\":true,\"stream_options\":{\"include_usage\":true},\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}");
        assertEquals(200, r.status);
        assertEquals("text/event-stream", r.contentType);
        String[] ev = readAll(r.events).split("\n\n");
        assertEquals(ChatHostTest.CHUNKS.length + 2, ev.length);
        for (int i = 0; i < ChatHostTest.CHUNKS.length; i++) assertEquals("data: " + ChatHostTest.CHUNKS[i], ev[i]);
        JSONObject usage = new JSONObject(ev[ChatHostTest.CHUNKS.length].substring(6));
        assertEquals(0, usage.getJSONArray("choices").length());
        assertEquals(1, usage.getJSONObject("usage").getInt("completion_tokens"));
        assertEquals("data: [DONE]", ev[ev.length - 1]);
        assertTrue("stream fields never reach the engine", !new JSONObject(engine.requests.get(0)).has("stream"));
        // without include_usage: no usage chunk
        r = call("POST", "/v1/chat/completions", "Bearer " + token, "{\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}");
        ev = readAll(r.events).split("\n\n");
        assertEquals(ChatHostTest.CHUNKS.length + 1, ev.length);
        assertEquals("data: [DONE]", ev[ev.length - 1]);
    }

    @Test public void aStreamRefusedBeforeItsFirstChunkIsAPlainHttpError() throws Exception {
        engine.gate = new CountDownLatch(1);
        ExecutorService pool = Executors.newSingleThreadExecutor();
        Future<ChatModels.Result> hub = pool.submit(() -> host.run("gemma-4-e4b-it", CHAT.getBytes(StandardCharsets.UTF_8)));
        assertTrue(engine.started.await(5, TimeUnit.SECONDS));
        LocalChatEndpoint.Reply busy = call("POST", "/v1/chat/completions", "Bearer " + token,
                "{\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}");
        assertEquals(503, busy.status);
        assertEquals("application/json", busy.contentType);
        assertEquals(null, busy.events);
        assertEquals(1, busy.retryAfter);
        engine.gate.countDown();
        assertEquals(200, hub.get(5, TimeUnit.SECONDS).status);
        pool.shutdownNow();
    }

    @Test public void aFailureAfterTheFirstChunkEndsTheStreamWithAnErrorEvent() throws Exception {
        LocalChatEndpoint.EventStream ev = new LocalChatEndpoint.EventStream(true);
        assertTrue(ev.chunk(ChatHostTest.CHUNKS[0]));
        org.junit.Assert.assertNull(ev.awaitStart());
        ev.finish(ChatHost.error(504, "timeout", "too long", 0));
        String[] got = readAll(ev).split("\n\n");
        assertEquals(2, got.length);
        assertEquals("timeout", new JSONObject(got[1].substring(6)).getJSONObject("error").getString("code"));
    }

    static long deadlineThreads() {
        return Thread.getAllStackTraces().keySet().stream().filter(t -> t.getName().equals("chat-endpoint-deadline")).count();
    }

    /** A reload stops the endpoint and starts another. */
    @Test public void aStoppedEndpointLeavesNoTimerThread() throws Exception {
        long before = deadlineThreads();
        for (int i = 0; i < 5; i++) {
            int port = freePort();
            LocalChatEndpoint live = LocalChatEndpoint.start(host, port, tmp.getRoot());
            HttpURLConnection c = (HttpURLConnection) new URL("http://127.0.0.1:" + port + "/v1/models").openConnection();
            assertEquals(401, c.getResponseCode());
            assertEquals(before + 1, deadlineThreads());
            live.stop();
        }
        for (int i = 0; i < 400 && deadlineThreads() > before; i++) Thread.sleep(5);
        assertEquals(before, deadlineThreads());
    }

    @Test public void tokensAreSentAtOnce() {
        boolean[] noDelay = {false};
        ep.createClientHandler(new java.net.Socket() { @Override public void setTcpNoDelay(boolean on) { noDelay[0] = on; } },
                new java.io.ByteArrayInputStream(new byte[0]));
        assertTrue(noDelay[0]);
    }

    /** Over a socket: the first chunk arrives while the engine still generates, the rest as it goes on. */
    @Test public void chunksArriveWhileTheEngineGenerates() throws Exception {
        int port = freePort();
        LocalChatEndpoint live = new LocalChatEndpoint(host, port, token);
        live.start(5000, true);
        engine.gate = new CountDownLatch(1);
        try (java.net.Socket s = new java.net.Socket("127.0.0.1", port)) {
            s.setSoTimeout(5000);
            byte[] body = "{\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}".getBytes(StandardCharsets.UTF_8);
            OutputStream o = s.getOutputStream();
            o.write(("POST /v1/chat/completions HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer " + token
                    + "\r\nContent-Type: application/json\r\nContent-Length: " + body.length + "\r\n\r\n").getBytes(StandardCharsets.US_ASCII));
            o.write(body);
            o.flush();
            InputStream in = s.getInputStream();
            StringBuilder seen = new StringBuilder();
            while (!seen.toString().contains("\"role\":\"assistant\"")) {
                int c = in.read();
                assertTrue("stream ended early: " + seen, c >= 0);
                seen.append((char) c);
            }
            String head = seen.toString();
            assertTrue(head, head.startsWith("HTTP/1.1 200"));
            assertTrue(head, head.toLowerCase(java.util.Locale.ROOT).contains("transfer-encoding: chunked"));
            assertTrue(head, head.contains("text/event-stream"));
            assertEquals("the engine is still generating", 1, engine.gate.getCount());
            engine.gate.countDown();
            String rest = new String(in.readAllBytes(), StandardCharsets.UTF_8);
            assertTrue(rest, rest.contains("\"content\":\"lo\"") && rest.contains("data: [DONE]") && rest.endsWith("0\r\n\r\n"));
        } finally {
            live.stop();
        }
    }

    /** Over a socket: a client that leaves during prefill (no chunk yet) cancels the answer, streamed or not. */
    @Test public void aClientLeavingBeforeTheFirstChunkCancels() throws Exception {
        int port = freePort();
        LocalChatEndpoint live = new LocalChatEndpoint(host, port, token);
        live.start(5000, true);
        try {
            for (String body : new String[]{"{\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}", CHAT}) {
                engine.cancelled = false;
                engine.started = new CountDownLatch(1);
                engine.prefill = new CountDownLatch(1);
                byte[] b = body.getBytes(StandardCharsets.UTF_8);
                try (java.net.Socket s = new java.net.Socket("127.0.0.1", port)) {
                    OutputStream o = s.getOutputStream();
                    o.write(("POST /v1/chat/completions HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer " + token
                            + "\r\nContent-Type: application/json\r\nContent-Length: " + b.length + "\r\n\r\n").getBytes(StandardCharsets.US_ASCII));
                    o.write(b);
                    o.flush();
                    assertTrue(engine.started.await(5, TimeUnit.SECONDS));
                }
                long end = System.currentTimeMillis() + 5000;
                while (!engine.cancelled && System.currentTimeMillis() < end) Thread.sleep(5);
                assertTrue("a client gone during prefill cancels: " + body, engine.cancelled);
                ChatModels.Result next;
                do { next = host.run("gemma-4-e4b-it", CHAT.getBytes(StandardCharsets.UTF_8), false, null); Thread.sleep(5); }
                while (next.status == 503 && System.currentTimeMillis() < end);
                assertNotEquals("the engine is free again", 503, next.status);
            }
            // a client that stays gets its answer, the watch does not cancel it
            engine.prefill = null;
            engine.cancelled = false;
            HttpURLConnection c = (HttpURLConnection) new URL("http://127.0.0.1:" + port + "/v1/chat/completions").openConnection();
            c.setRequestMethod("POST");
            c.setDoOutput(true);
            c.setRequestProperty("Authorization", "Bearer " + token);
            try (OutputStream o = c.getOutputStream()) { o.write(CHAT.getBytes(StandardCharsets.UTF_8)); }
            assertEquals(200, c.getResponseCode());
            c.disconnect();
        } finally {
            live.stop();
        }
    }

    @Test public void closingTheStreamCancelsTheAnswer() throws Exception {
        engine.gate = new CountDownLatch(1);
        LocalChatEndpoint.Reply r = call("POST", "/v1/chat/completions", "Bearer " + token,
                "{\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}");
        assertEquals(200, r.status);
        r.events.close(); // NanoHTTPD closes the body when a write to the client fails
        long end = System.currentTimeMillis() + 5000;
        while (!engine.cancelled && System.currentTimeMillis() < end) Thread.sleep(5);
        assertTrue("a client that leaves cancels the answer", engine.cancelled);
        assertEquals(-1, r.events.read());
        end = System.currentTimeMillis() + 5000;
        ChatModels.Result next;
        do { next = host.run("gemma-4-e4b-it", CHAT.getBytes(StandardCharsets.UTF_8), false, null); Thread.sleep(5); }
        while (next.status == 503 && System.currentTimeMillis() < end);
        assertNotEquals("the engine is free again", 503, next.status);
    }

    @Test public void sizeLimits() throws Exception {
        Map<String, String> h = new HashMap<>();
        h.put("authorization", "Bearer " + token);
        assertEquals(411, ep.handle("POST", "/v1/chat/completions", h, new ByteArrayInputStream(new byte[0])).status);
        h.put("content-length", String.valueOf(LocalChatEndpoint.MAX_BODY + 1));
        assertEquals(413, ep.handle("POST", "/v1/chat/completions", h, new ByteArrayInputStream(new byte[0])).status);
        h.put("content-length", "100");
        assertEquals(400, ep.handle("POST", "/v1/chat/completions", h, new ByteArrayInputStream(new byte[10])).status);
        assertTrue(engine.requests.isEmpty());
    }

    @Test public void oneRequestAtATime() throws Exception {
        engine.gate = new CountDownLatch(1);
        ExecutorService pool = Executors.newSingleThreadExecutor();
        Future<LocalChatEndpoint.Reply> first = pool.submit(() -> call("POST", "/v1/chat/completions", "Bearer " + token, CHAT));
        assertTrue(engine.started.await(5, TimeUnit.SECONDS));
        LocalChatEndpoint.Reply busy = call("POST", "/v1/chat/completions", "Bearer " + token, CHAT);
        assertEquals(503, busy.status);
        assertEquals(1, busy.retryAfter);
        engine.gate.countDown();
        assertEquals(200, first.get(5, TimeUnit.SECONDS).status);
        pool.shutdownNow();
    }

    @Test public void listensOnLoopbackOnly() throws Exception {
        int port;
        try (ServerSocket s = new ServerSocket(0)) { port = s.getLocalPort(); }
        LocalChatEndpoint live = new LocalChatEndpoint(host, port, token);
        live.start(5000, true);
        try {
            assertEquals("127.0.0.1", live.getHostname());
            HttpURLConnection c = (HttpURLConnection) new URL("http://127.0.0.1:" + port + "/v1/models").openConnection();
            assertEquals(401, c.getResponseCode());
            c.disconnect();
            c = (HttpURLConnection) new URL("http://127.0.0.1:" + port + "/v1/chat/completions").openConnection();
            c.setRequestMethod("POST");
            c.setDoOutput(true);
            c.setRequestProperty("Authorization", "Bearer " + token);
            c.setRequestProperty("Content-Type", "application/json");
            try (OutputStream o = c.getOutputStream()) { o.write(CHAT.getBytes(StandardCharsets.UTF_8)); }
            assertEquals(200, c.getResponseCode());
            try (InputStream in = c.getInputStream()) {
                assertEquals("chat.completion", new JSONObject(new String(in.readAllBytes(), StandardCharsets.UTF_8)).getString("object"));
            }
            // the server socket is bound to the loopback address, not the wildcard
            java.lang.reflect.Field f = fi.iki.elonen.NanoHTTPD.class.getDeclaredField("myServerSocket");
            f.setAccessible(true);
            ServerSocket ss = (ServerSocket) f.get(live);
            assertTrue(ss.getInetAddress().isLoopbackAddress());
        } finally {
            live.stop();
        }
    }
}
