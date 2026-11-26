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
        token = LocalChatEndpoint.token(tmp.getRoot());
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

    @Test public void tokenIsRandomPerInstallAndKept() throws Exception {
        assertTrue(token.matches("[0-9a-f]{64}"));
        assertEquals(token, LocalChatEndpoint.token(tmp.getRoot()));
        File f = new File(tmp.getRoot(), LocalChatEndpoint.TOKEN_FILE);
        assertEquals(token, new String(Files.readAllBytes(f.toPath()), StandardCharsets.US_ASCII).trim());
        TemporaryFolder other = new TemporaryFolder(); other.create();
        assertNotEquals(token, LocalChatEndpoint.token(other.getRoot()));
        other.delete();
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

    @Test public void streamIsOnePieceOfServerSentEvents() throws Exception {
        LocalChatEndpoint.Reply r = call("POST", "/v1/chat/completions", "Bearer " + token,
                "{\"stream\":true,\"stream_options\":{\"include_usage\":true},\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}");
        assertEquals(200, r.status);
        assertEquals("text/event-stream", r.contentType);
        String[] ev = r.body.split("\n\n");
        assertEquals(3, ev.length);
        JSONObject one = new JSONObject(ev[0].substring("data: ".length()));
        assertEquals("hello", one.getJSONArray("choices").getJSONObject(0).getJSONObject("delta").getString("content"));
        assertEquals("stop", one.getJSONArray("choices").getJSONObject(0).getString("finish_reason"));
        assertEquals(1, new JSONObject(ev[1].substring(6)).getJSONObject("usage").getInt("completion_tokens"));
        assertEquals("data: [DONE]", ev[2]);
        assertTrue("stream fields never reach the engine", !new JSONObject(engine.requests.get(0)).has("stream"));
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
