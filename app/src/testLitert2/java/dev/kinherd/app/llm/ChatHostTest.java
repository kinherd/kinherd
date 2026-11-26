// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.chat.ChatPackageTest;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Test;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;

public class ChatHostTest {
    static final byte[] HI = "{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}".getBytes(StandardCharsets.UTF_8);
    static final String ANSWER = "{\"object\":\"chat.completion\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},"
            + "\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":1,\"total_tokens\":10}}";

    /** A fake engine: records requests; blocks while {@code gate} is closed; cancel releases it with 499. */
    static final class FakeEngine implements ChatHost.Engine {
        final List<String> requests = Collections.synchronizedList(new ArrayList<>());
        volatile CountDownLatch gate, started = new CountDownLatch(1);
        volatile boolean cancelled, closed;
        @Override public String complete(String body) throws LlamaException {
            requests.add(body);
            started.countDown();
            CountDownLatch g = gate;
            if (g != null) try { g.await(10, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            if (cancelled) throw new LlamaException(499, "cancelled", "cancelled");
            return ANSWER;
        }
        @Override public void cancel() { cancelled = true; CountDownLatch g = gate; if (g != null) g.countDown(); }
        @Override public void close() { closed = true; }
    }

    final FakeEngine engine = new FakeEngine();
    final List<String> log = Collections.synchronizedList(new ArrayList<>());
    final ExecutorService pool = Executors.newCachedThreadPool();
    ChatHost host;

    static ModelPackage pkg(JSONObject manifest) throws Exception {
        return new ModelPackage(ModelManifest.parse(manifest.toString()), new File("/x"), null);
    }

    ChatHost host(int queueSize, int timeoutSec, ChatHost.Opener opener) throws Exception {
        host = new ChatHost(List.of(pkg(ChatPackageTest.chat().put("llm", new JSONObject().put("maxTokens", 256)))),
                new ChatModels.Options(queueSize, 18089, new File("/nope"), timeoutSec), log::add, opener);
        host.load();
        host.awaitLoaded(5000);
        return host;
    }

    @After public void tearDown() { if (host != null) host.close(); pool.shutdownNow(); }

    @Test public void answersWithUsageAndTheMappedBody() throws Exception {
        host(2, 60, (p, c) -> engine);
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI);
        assertEquals(200, r.status);
        assertEquals(ANSWER, r.json);
        assertEquals(9, r.usage.getInt("input_tokens"));
        assertEquals(1, r.usage.getInt("output_tokens"));
        JSONObject sent = new JSONObject(engine.requests.get(0));
        assertEquals("gemma-4-e4b-it", sent.getString("model"));
        assertEquals(256, sent.getInt("max_tokens"));
        JSONObject m = host.models().getJSONObject(0);
        assertEquals("chat", m.getString("task"));
        assertEquals("loaded", m.getString("state"));
        assertEquals("llama.cpp-cpu", m.getString("backend"));
    }

    @Test public void engineSettingsComeFromTheManifest() throws Exception {
        LlamaEngine.Config[] seen = new LlamaEngine.Config[1];
        host(2, 60, (p, c) -> { seen[0] = c; return engine; });
        assertEquals(4096, seen[0].contextSize);
        assertEquals(4, seen[0].threads);
        assertEquals("q8_0", seen[0].kvType);
        assertEquals(256, seen[0].maxTokens);
    }

    @Test public void aFailedLoadAnswers503AndAWrongIdOr400() throws Exception {
        host(2, 60, (p, c) -> { throw new LlamaException(500, "unavailable", "model sha256 mismatch: pinned aaaa"); });
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI);
        assertEquals(503, r.status);
        assertTrue(r.json, r.json.contains("model sha256 mismatch"));
        assertEquals("failed", host.models().getJSONObject(0).getString("state"));
        assertEquals(404, host.run("other", HI).status);
        ChatHost ok = new ChatHost(List.of(pkg(ChatPackageTest.chat())), new ChatModels.Options(1, 18089, new File("/nope"), 60), log::add, (p, c) -> engine);
        ok.load(); ok.awaitLoaded(5000);
        assertEquals(400, ok.run("gemma-4-e4b-it", "{\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"image_url\"}]}]}".getBytes(StandardCharsets.UTF_8)).status);
        ok.close();
        assertTrue(engine.closed);
    }

    @Test public void oneRequestAtATimeTheEndpointGets503AndTheHubQueue429() throws Exception {
        host(1, 60, (p, c) -> engine);
        engine.gate = new CountDownLatch(1);
        Future<ChatModels.Result> first = pool.submit(() -> host.run("gemma-4-e4b-it", HI));
        assertTrue(engine.started.await(5, TimeUnit.SECONDS));
        ChatModels.Result local = host.run("gemma-4-e4b-it", HI, false);
        assertEquals(503, local.status);
        assertEquals(1, local.retryAfter);
        Future<ChatModels.Result> queued = pool.submit(() -> host.run("gemma-4-e4b-it", HI)); // waits (queueSize 1)
        long end = System.currentTimeMillis() + 5000;
        while (host.waiting() < 1 && System.currentTimeMillis() < end) Thread.sleep(5);
        ChatModels.Result over = host.run("gemma-4-e4b-it", HI);
        assertEquals("a second waiter beyond queueSize", 429, over.status);
        engine.gate.countDown();
        assertEquals(200, first.get(5, TimeUnit.SECONDS).status);
        assertEquals(200, queued.get(5, TimeUnit.SECONDS).status);
    }

    @Test public void aModelTheRevocationListNamesIsUnloadedAndRefused() throws Exception {
        boolean[] listed = {false};
        List<String> checked = Collections.synchronizedList(new ArrayList<>());
        host = new ChatHost(List.of(pkg(ChatPackageTest.chat())), new ChatModels.Options(1, 18089, new File("/nope"), 60,
                (id, v) -> { checked.add(id + " " + v); return listed[0]; }), log::add, (p, c) -> engine);
        host.load();
        host.awaitLoaded(5000);
        assertEquals(200, host.run("gemma-4-e4b-it", HI).status);
        listed[0] = true; // a newer list names it
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI);
        assertEquals(503, r.status);
        assertTrue(r.json, r.json.contains("revoked"));
        assertEquals("revoked", host.models().getJSONObject(0).getString("state"));
        long end = System.currentTimeMillis() + 5000;
        while (!engine.closed && System.currentTimeMillis() < end) Thread.sleep(5);
        assertTrue("the engine is unloaded", engine.closed);
        listed[0] = false;
        assertEquals("stays refused until a restart", 503, host.run("gemma-4-e4b-it", HI).status);
        assertEquals(1, engine.requests.size());
        assertEquals("gemma-4-e4b-it 1", checked.get(0));
    }

    @Test public void aTooLongAnswerIsCancelledWith504() throws Exception {
        host(1, 1, (p, c) -> engine);
        engine.gate = new CountDownLatch(1);
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI);
        assertEquals(504, r.status);
        assertTrue(engine.cancelled);
        assertNull(r.usage);
    }
}
