// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.content.Context;

import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.api.GatewayApi;
import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.model.ModelRegistry;
import dev.kinherd.app.model.Sha256Verifier;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.AfterClass;
import org.junit.BeforeClass;
import org.junit.Test;
import org.junit.runner.RunWith;

import java.io.File;
import java.io.OutputStream;
import java.net.ConnectException;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;

/**
 * A chat package (the pinned stories260K GGUF) through the real engine: as a hub job (GatewayApi.hubRun, the path
 * HubLink's run frames take) with usage for the result frame, and through the on-device endpoint on 127.0.0.1.
 */
@RunWith(AndroidJUnit4.class)
public class ChatHubPathTest {
    static final int PORT = 18089;
    static ChatModels chat;
    static GatewayApi api;
    static ModelScheduler sched;
    static File privateDir;

    @BeforeClass public static void setUp() throws Exception {
        LlamaEngineSmokeTest.copyModel();
        Context app = InstrumentationRegistry.getInstrumentation().getTargetContext();
        File dir = new File(app.getCacheDir(), "models/stories260k");
        dir.mkdirs();
        Files.copy(LlamaEngineSmokeTest.gguf.toPath(), new File(dir, "stories260K.gguf").toPath(), java.nio.file.StandardCopyOption.REPLACE_EXISTING);
        JSONObject m = new JSONObject().put("schema", 1).put("id", "stories260k").put("version", "1").put("task", "chat")
                .put("file", "stories260K.gguf").put("sha256", LlamaEngineSmokeTest.SHA).put("runtime", "llama.cpp")
                .put("accelerators", new JSONArray().put("cpu")).put("memoryMB", 16)
                .put("llm", new JSONObject().put("contextSize", 512).put("threads", 2).put("batch", 64).put("maxTokens", 32));
        Files.write(new File(dir, "manifest.json").toPath(), m.toString().getBytes(StandardCharsets.UTF_8));
        ModelPackage pkg = new ModelRegistry(new Sha256Verifier()).load(dir);
        privateDir = new File(app.getCacheDir(), "chat-private");
        privateDir.mkdirs();
        chat = ChatModels.create(List.of(pkg), new ChatModels.Options(2, PORT, privateDir, 60), s -> {});
        for (int i = 0; i < 500 && !"loaded".equals(chat.models().getJSONObject(0).getString("state")); i++) Thread.sleep(10);
        sched = new ModelScheduler(Collections.emptyMap(), new RunnerSelector((p, a) -> null), new ModelScheduler.Options(1, 0, 1000),
                () -> 0L, b -> {}, (i, x) -> {});
        api = new GatewayApi(new GatewayApi.Settings("pixel-test", "0.2", null, 1 << 20, 1024, 60),
                TokenStore.parse(new JSONObject().put("m".repeat(40), "mac"), 120), new RateLimiter(() -> 0L), sched, (b, x) -> null,
                new Metrics(), e -> {}, () -> 0L, new HashMap<>());
        api.chat(chat);
    }

    @AfterClass public static void tearDown() { chat.close(); sched.shutdown(); }

    static byte[] req(boolean stream) throws Exception {
        JSONObject o = new JSONObject().put("model", "stories260k").put("max_tokens", 8).put("temperature", 0)
                .put("messages", new JSONArray().put(new JSONObject().put("role", "user").put("content", "Once upon a time")));
        if (stream) o.put("stream", true);
        return o.toString().getBytes(StandardCharsets.UTF_8);
    }

    @Test public void announcedAsAChatModel() throws Exception {
        JSONObject m = chat.models().getJSONObject(0);
        assertEquals("chat", m.getString("task"));
        assertEquals("loaded", m.getString("state"));
        assertEquals("llama.cpp-cpu", m.getString("backend"));
    }

    @Test public void hubJobAnswersWithUsage() throws Exception {
        ApiResponse r = api.hubRun("home-hub", "stories260k", "application/json", req(false), "hub-lan", false);
        assertEquals(r.body, 200, r.status);
        JSONObject c = new JSONObject(r.body);
        assertEquals("chat.completion", c.getString("object"));
        assertEquals("stories260k", c.getString("model"));
        assertTrue(r.usage().getInt("input_tokens") > 3);
        assertTrue(r.usage().getInt("output_tokens") >= 1);
        assertEquals(c.getJSONObject("usage").getInt("prompt_tokens"), r.usage().getInt("input_tokens"));
        assertEquals(403, api.hubRun("home-hub", "stories260k", "application/json", req(false), null, true).status);
    }

    /** The body of a chunked HTTP/1.1 response. */
    static String dechunk(String body) {
        StringBuilder out = new StringBuilder();
        int i = 0;
        while (true) {
            int eol = body.indexOf("\r\n", i);
            int n = Integer.parseInt(body.substring(i, eol).trim(), 16);
            if (n == 0) return out.toString();
            out.append(body, eol + 2, eol + 2 + n); // ASCII-safe for these tests' token text
            i = eol + 2 + n + 2;
        }
    }

    @Test public void hubJobStreamsChunksThenAnswersWithUsage() throws Exception {
        List<String> chunks = Collections.synchronizedList(new java.util.ArrayList<>());
        ApiResponse r = api.hubRun("home-hub", "stories260k", "application/json", req(false), "hub-lan", false, new ChatModels.Job(chunks::add));
        assertEquals(r.body, 200, r.status);
        assertTrue(chunks.toString(), chunks.size() >= 3); // role, tokens, finish
        StringBuilder text = new StringBuilder();
        for (String c : chunks) {
            JSONObject o = new JSONObject(c);
            assertEquals("chat.completion.chunk", o.getString("object"));
            JSONObject d = o.getJSONArray("choices").getJSONObject(0).getJSONObject("delta");
            if (d.has("content") && !d.isNull("content")) text.append(d.getString("content"));
        }
        JSONObject c = new JSONObject(r.body);
        assertEquals("the chunks add up to the answer", c.getJSONArray("choices").getJSONObject(0).getJSONObject("message").getString("content"), text.toString());
        assertTrue(r.usage().getInt("output_tokens") >= 1);
        assertTrue(chat.streams());
        assertTrue(chat.status().get(0).lastTokensPerSecond > 0);
    }

    @Test public void hubCancelStopsAStreamedAnswer() throws Exception {
        ChatModels.Job[] job = new ChatModels.Job[1];
        int[] n = {0};
        job[0] = new ChatModels.Job(c -> { if (++n[0] == 2) job[0].cancel(); return true; }); // the hub cancels after the first token
        byte[] body = new JSONObject(new String(req(false), StandardCharsets.UTF_8)).put("max_tokens", 32).toString().getBytes(StandardCharsets.UTF_8);
        ApiResponse r = api.hubRun("home-hub", "stories260k", "application/json", body, "hub-lan", false, job[0]);
        assertEquals(r.body, 499, r.status);
        assertTrue(r.body, r.body.contains("cancelled"));
        assertTrue("stopped early: " + n[0], n[0] < 32);
        assertEquals("the engine is free again", 200, api.hubRun("home-hub", "stories260k", "application/json", req(false), null, false).status);
    }

    /** A raw HTTP/1.1 exchange (the app's network security config forbids cleartext for its own HTTP clients). */
    static String[] http(String method, String path, String token, byte[] body) throws Exception {
        try (Socket s = new Socket("127.0.0.1", PORT)) {
            s.setSoTimeout(60_000);
            StringBuilder h = new StringBuilder(method + " " + path + " HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n");
            if (token != null) h.append("Authorization: Bearer ").append(token).append("\r\n");
            if (body != null) h.append("Content-Type: application/json\r\nContent-Length: ").append(body.length).append("\r\n");
            OutputStream o = s.getOutputStream();
            o.write(h.append("\r\n").toString().getBytes(StandardCharsets.US_ASCII));
            if (body != null) o.write(body);
            o.flush();
            String all = new String(s.getInputStream().readAllBytes(), StandardCharsets.UTF_8);
            int sp = all.indexOf(' '), end = all.indexOf("\r\n\r\n");
            return new String[]{all.substring(sp + 1, sp + 4), all.substring(end + 4)};
        }
    }

    @Test public void endpointNeedsTheTokenFromPrivateStorage() throws Exception {
        String token = new String(Files.readAllBytes(new File(privateDir, LocalChatEndpoint.TOKEN_FILE).toPath()), StandardCharsets.US_ASCII).trim();
        assertEquals("401", http("GET", "/v1/models", null, null)[0]);
        assertEquals("401", http("GET", "/v1/models", "0".repeat(64), null)[0]);
        String[] ok = http("GET", "/v1/models", token, null);
        assertEquals("200", ok[0]);
        assertEquals("stories260k", new JSONObject(ok[1]).getJSONArray("data").getJSONObject(0).getString("id"));
        String[] sse = http("POST", "/v1/chat/completions", token, req(true));
        assertEquals(sse[1], "200", sse[0]);
        String events = dechunk(sse[1]);
        assertTrue(events, events.startsWith("data: {") && events.endsWith("data: [DONE]\n\n"));
        int content = 0;
        for (String ev : events.split("\n\n")) {
            if (ev.equals("data: [DONE]")) continue;
            JSONObject c = new JSONObject(ev.substring(6));
            assertEquals("chat.completion.chunk", c.getString("object"));
            JSONArray ch = c.getJSONArray("choices");
            if (ch.length() > 0 && !ch.getJSONObject(0).getJSONObject("delta").optString("content", "").isEmpty()) content++;
        }
        assertTrue("streamed token by token: " + events, content >= 2);
        String[] plain = http("POST", "/v1/chat/completions", token, req(false));
        assertEquals("200", plain[0]);
        assertTrue(new JSONObject(plain[1]).getJSONObject("usage").getInt("prompt_tokens") > 3);
    }

    @Test public void endpointIsNotReachableOnTheLan() throws Exception {
        // every non-loopback address of the device: nothing listens there
        for (java.net.NetworkInterface ni : Collections.list(java.net.NetworkInterface.getNetworkInterfaces())) {
            for (java.net.InetAddress a : Collections.list(ni.getInetAddresses())) {
                if (a.isLoopbackAddress() || !(a instanceof java.net.Inet4Address)) continue;
                try (Socket s = new Socket()) {
                    s.connect(new InetSocketAddress(a, PORT), 500);
                    fail("the chat endpoint answers on " + a);
                } catch (ConnectException expected) {
                    // refused: bound to 127.0.0.1 only
                }
            }
        }
    }
}
