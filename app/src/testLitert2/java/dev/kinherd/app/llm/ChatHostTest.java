// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertNotNull;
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
import java.util.concurrent.atomic.AtomicBoolean;

public class ChatHostTest {
    static final byte[] HI = "{\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}".getBytes(StandardCharsets.UTF_8);
    static final String ANSWER = "{\"object\":\"chat.completion\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"hello\"},"
            + "\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":1,\"total_tokens\":10},"
            + "\"timings\":{\"predicted_n\":1,\"predicted_ms\":80,\"predicted_per_second\":12.5}}";
    /** The chunks the fake engine streams to a sink, in order. */
    static final String[] CHUNKS = {
            "{\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":null},\"finish_reason\":null}]}",
            "{\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel\"},\"finish_reason\":null}]}",
            "{\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":null}]}",
            "{\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}"};

    /**
     * A fake engine: records requests; with a sink streams {@link #CHUNKS} (the first before {@code gate}, the rest
     * after); blocks while {@code gate} is closed; cancel (or a sink that says stop) ends it with 499.
     */
    static class FakeEngine implements ChatHost.Engine {
        final List<String> requests = Collections.synchronizedList(new ArrayList<>());
        volatile CountDownLatch gate, started = new CountDownLatch(1);
        /** When set: the engine waits on it (or a cancel) before its first chunk, as in a long prefill. */
        volatile CountDownLatch prefill;
        volatile boolean cancelled, closed;
        final List<String> scopes = Collections.synchronizedList(new ArrayList<>());
        @Override public String complete(String body, LlamaEngine.ChunkSink sink, String scope) throws LlamaException {
            requests.add(body);
            this.scopes.add(scope);
            CountDownLatch pf = prefill;
            if (pf != null) {
                started.countDown();
                try { pf.await(10, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
                if (cancelled) throw new LlamaException(499, "cancelled", "cancelled");
            }
            if (sink != null && !sink.onChunk(CHUNKS[0])) cancelled = true;
            started.countDown();
            CountDownLatch g = gate;
            if (g != null) try { g.await(10, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            for (int i = 1; sink != null && i < CHUNKS.length && !cancelled; i++) if (!sink.onChunk(CHUNKS[i])) cancelled = true;
            if (cancelled) throw new LlamaException(499, "cancelled", "cancelled");
            return ANSWER;
        }
        @Override public void cancel() {
            cancelled = true;
            CountDownLatch g = gate; if (g != null) g.countDown();
            CountDownLatch pf = prefill; if (pf != null) pf.countDown();
        }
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

    @After public void tearDown() throws Exception {
        try { if (host != null) pool.submit(host::close).get(20, TimeUnit.SECONDS); } // a lost engine lock fails the test instead of hanging it
        finally { pool.shutdownNow(); }
    }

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

    @Test public void hubJobsAreUnscopedTheOwnersEndpointHasItsOwnScope() throws Exception {
        // a hub job may come from anyone: the engine keeps only the public prompt prefix; the endpoint is the owner's
        host(2, 60, (p, c) -> engine);
        assertEquals(200, host.run("gemma-4-e4b-it", HI).status);
        assertEquals(200, host.run("gemma-4-e4b-it", HI, false, null).status);
        assertEquals(java.util.Arrays.asList(LlamaEngine.SCOPE_NONE, LlamaEngine.SCOPE_OWNER), engine.scopes);
    }

    static byte[] withTicket(String t) {
        return ("{\"cache_ticket\":\"" + t + "\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}").getBytes(StandardCharsets.UTF_8);
    }

    @Test public void aSealedJobGetsACacheTicketAndItsCallerKeepsTheScopeWithIt() throws Exception {
        host(2, 60, (p, c) -> engine);
        ChatModels.Result first = host.run("gemma-4-e4b-it", HI, new ChatModels.Job(null, true));
        assertEquals(200, first.status);
        String t = new JSONObject(first.json).getString("cache_ticket");
        assertTrue(t, t.matches("[A-Za-z0-9_-]{43}"));
        assertEquals(LlamaEngine.scopeOfTicket(t), engine.scopes.get(0));
        // the ticket is never passed to the engine
        assertFalse(new JSONObject(engine.requests.get(0)).has("cache_ticket"));

        ChatModels.Result again = host.run("gemma-4-e4b-it", withTicket(t), new ChatModels.Job(null, true));
        assertEquals(t, new JSONObject(again.json).getString("cache_ticket"));
        assertEquals(LlamaEngine.scopeOfTicket(t), engine.scopes.get(1));
        assertFalse(new JSONObject(engine.requests.get(1)).has("cache_ticket"));

        // a malformed ticket: a new one (a new scope)
        ChatModels.Result bad = host.run("gemma-4-e4b-it", withTicket("short"), new ChatModels.Job(null, true));
        String t2 = new JSONObject(bad.json).getString("cache_ticket");
        assertNotEquals(t, t2);
        assertEquals(LlamaEngine.scopeOfTicket(t2), engine.scopes.get(2));
        // a well-formed ticket this engine did not issue (another key, or a fixed value two callers agreed on): a new one
        String forged = ChatRequest.newCacheTicket(ChatRequest.newTicketKey());
        ChatModels.Result f = host.run("gemma-4-e4b-it", withTicket(forged), new ChatModels.Job(null, true));
        String t3 = new JSONObject(f.json).getString("cache_ticket");
        assertNotEquals(forged, t3);
        assertEquals(LlamaEngine.scopeOfTicket(t3), engine.scopes.get(3));
        String fixed = "A".repeat(43);
        ChatModels.Result g = host.run("gemma-4-e4b-it", withTicket(fixed), new ChatModels.Job(null, true));
        assertNotEquals(fixed, new JSONObject(g.json).getString("cache_ticket"));
    }

    @Test public void ticketsAreSignedByTheEngineKey() {
        byte[] k = ChatRequest.newTicketKey(), other = ChatRequest.newTicketKey();
        String t = ChatRequest.newCacheTicket(k);
        assertTrue(ChatRequest.validCacheTicket(k, t));
        assertFalse(ChatRequest.validCacheTicket(other, t));
        char[] c = t.toCharArray();
        c[5] = c[5] == 'A' ? 'B' : 'A';
        assertFalse("one changed character", ChatRequest.validCacheTicket(k, new String(c)));
        assertFalse(ChatRequest.validCacheTicket(k, null));
        assertFalse(ChatRequest.validCacheTicket(null, t));
        assertFalse(ChatRequest.validCacheTicket(k, t + "x"));
    }

    @Test public void theLogLineOfASealedJobHasNoPromptFactsAndNoTicket() throws Exception {
        host(2, 60, (p, c) -> engine);
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI, new ChatModels.Job(null, true));
        String t = new JSONObject(r.json).getString("cache_ticket");
        String line = null;
        for (String l : log) if (l.startsWith("chat job ")) line = l;
        assertNotNull("a line per job: " + log, line);
        assertTrue(line, line.startsWith("chat job gemma-4-e4b-it: sealed, answer "));
        assertFalse(line, line.contains("prompt") || line.contains("cached") || line.contains("first token") || line.contains(t));
        host.run("gemma-4-e4b-it", HI, false, null);
        assertTrue(log.get(log.size() - 1), log.get(log.size() - 1).contains("owner, prompt 9 tok"));
    }

    @Test public void aTicketInAnUnsealedJobIsIgnored() throws Exception {
        // the hub reads an unsealed request: a ticket there would let it reuse that caller's scope later
        host(2, 60, (p, c) -> engine);
        String t = ChatRequest.newCacheTicket(ChatRequest.newTicketKey());
        ChatModels.Result r = host.run("gemma-4-e4b-it", withTicket(t), new ChatModels.Job(null));
        assertEquals(200, r.status);
        assertFalse(new JSONObject(r.json).has("cache_ticket"));
        assertEquals(LlamaEngine.SCOPE_NONE, engine.scopes.get(0));
        ChatModels.Result own = host.run("gemma-4-e4b-it", withTicket(t), false, null);
        assertFalse(new JSONObject(own.json).has("cache_ticket"));
        assertEquals(LlamaEngine.SCOPE_OWNER, engine.scopes.get(1));
    }

    @Test public void theJobLineHasOnlyTimings() {
        String out = "{\"usage\":{\"prompt_tokens\":449,\"completion_tokens\":120},\"timings\":{\"cache_n\":400,\"prompt_n\":49,"
                + "\"prompt_per_second\":61.24,\"ttft_ms\":1310,\"predicted_n\":120,\"predicted_per_second\":9.1,\"total_ms\":14512}}";
        assertEquals("hub, prompt 449 tok (cached 400, read 49 at 61.2 tok/s), first token 1.31 s, answer 120 tok at 9.1 tok/s, total 14.5 s",
                ChatRequest.jobLine(out, "hub"));
        assertEquals("sealed, answer 120 tok at 9.1 tok/s, total 14.5 s", ChatRequest.jobLine(out, "sealed"));
        assertNull(ChatRequest.jobLine("{\"usage\":{\"prompt_tokens\":9}}", "hub"));
    }

    @Test public void theAdapterComesFromThePackage() throws Exception {
        assertEquals(null, ChatHost.adapter(pkg(ChatPackageTest.chat())));
        JSONObject m = ChatPackageTest.chat().put("files", new org.json.JSONArray().put(new JSONObject().put("name", "ad.gguf").put("sha256", "c".repeat(64))))
                .put("llm", new JSONObject().put("lora", "ad.gguf").put("loraScale", 0.5));
        LlamaEngine.Adapter a = ChatHost.adapter(pkg(m));
        assertEquals(new File("/x", "ad.gguf"), a.file);
        assertEquals("c".repeat(64), a.sha256);
        assertEquals(0.5f, a.scale, 0f);
        m.getJSONObject("llm").remove("loraScale");
        assertEquals(1f, ChatHost.adapter(pkg(m)).scale, 0f);
    }

    @Test public void gpuLayersComeFromTheManifest() throws Exception {
        assertEquals(99, ChatHost.config(ModelManifest.parse(ChatPackageTest.chat().put("llm", new JSONObject().put("gpuLayers", 99)).toString()).llm).gpuLayers);
        assertEquals(0, ChatHost.config(ModelManifest.Llm.DEFAULTS).gpuLayers);
    }

    @Test public void theCpuMaskComesFromTheManifest() throws Exception {
        assertEquals("4-7", ChatHost.config(ModelManifest.parse(ChatPackageTest.chat().put("llm", new JSONObject().put("cpuMask", "4-7")).toString()).llm).cpuMask);
        assertEquals(null, ChatHost.config(ModelManifest.Llm.DEFAULTS).cpuMask);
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
        ChatModels.Result local = host.run("gemma-4-e4b-it", HI, false, null);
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

    static byte[] ask(String text, int maxTokens) throws Exception {
        JSONObject o = new JSONObject(new String(HI, StandardCharsets.UTF_8));
        o.getJSONArray("messages").getJSONObject(0).put("content", text);
        return (maxTokens == 0 ? o : o.put("max_tokens", maxTokens)).toString().getBytes(StandardCharsets.UTF_8);
    }

    private int maxTokensOfTheLastRequest() throws Exception {
        return new JSONObject(engine.requests.get(engine.requests.size() - 1)).getInt("max_tokens");
    }

    @Test public void anotherOwnersAnswerIsShorter() throws Exception {
        host = new ChatHost(List.of(pkg(ChatPackageTest.chat().put("llm", new JSONObject().put("maxTokens", 2048))),
                pkg(ChatPackageTest.chat().put("id", "small").put("llm", new JSONObject().put("maxTokens", 256)))),
                new ChatModels.Options(1, 18089, new File("/nope"), 60), log::add, (p, c) -> engine);
        host.load();
        host.awaitLoaded(5000);
        ChatModels.Job sealed = new ChatModels.Job(null, true);
        int[][] askedAndGot = {{0, 400}, {4000, 400}, {401, 400}, {50, 50}};
        for (int[] x : askedAndGot) {
            assertEquals(200, host.runOther("gemma-4-e4b-it", ask("hi", x[0]), sealed).status);
            assertEquals("asked for " + x[0], x[1], maxTokensOfTheLastRequest());
        }
        assertEquals(200, host.runOther("small", HI, sealed).status);
        assertEquals("the package allows less", 256, maxTokensOfTheLastRequest());
        assertEquals(200, host.run("gemma-4-e4b-it", HI, sealed).status);
        assertEquals("the owner's own sealed job", 2048, maxTokensOfTheLastRequest());
    }

    /** Requests of other owners that come all the time: the owner's job waits for the one that runs, and for no second one. */
    @Test public void theOwnersJobWaitsForOneAnswerOfAnotherOwnerAtMost() throws Exception {
        host(1, 60, (p, c) -> engine);
        for (int round = 0; round < 20; round++) {
            engine.requests.clear();
            engine.started = new CountDownLatch(1);
            engine.gate = new CountDownLatch(1);
            Future<ChatModels.Result> running = pool.submit(() -> host.runOther("gemma-4-e4b-it", ask("other", 0), new ChatModels.Job(null, true)));
            assertTrue(engine.started.await(5, TimeUnit.SECONDS));
            assertEquals("another owner's job never waits", 429, host.runOther("gemma-4-e4b-it", ask("other", 0), new ChatModels.Job(null, true)).status);
            Future<ChatModels.Result> own = pool.submit(() -> host.run("gemma-4-e4b-it", ask("own", 0)));
            while (host.waiting() < 1) Thread.sleep(1);
            List<Future<?>> more = new ArrayList<>();
            for (int i = 0; i < 3; i++) more.add(pool.submit(() -> {
                while (!own.isDone()) { host.runOther("gemma-4-e4b-it", ask("other", 0), new ChatModels.Job(null, true)); Thread.yield(); }
                return null;
            }));
            engine.gate.countDown();
            assertEquals(200, running.get(10, TimeUnit.SECONDS).status);
            assertEquals(200, own.get(10, TimeUnit.SECONDS).status);
            for (Future<?> f : more) f.get(10, TimeUnit.SECONDS);
            assertTrue(engine.requests.toString(), engine.requests.get(0).contains("\"other\"") && engine.requests.get(1).contains("\"own\""));
        }
    }

    /** The on-device endpoint does not wait: told "busy", the owner gets the engine at the next try. */
    @Test public void afterABusyAnswerTheEndpointIsNext() throws Exception {
        host(1, 60, (p, c) -> engine);
        engine.gate = new CountDownLatch(1);
        Future<ChatModels.Result> running = pool.submit(() -> host.runOther("gemma-4-e4b-it", HI, new ChatModels.Job(null, true)));
        assertTrue(engine.started.await(5, TimeUnit.SECONDS));
        assertEquals(503, host.run("gemma-4-e4b-it", HI, false, null).status);
        engine.gate.countDown();
        assertEquals(200, running.get(5, TimeUnit.SECONDS).status);
        assertEquals("the owner is next", 429, host.runOther("gemma-4-e4b-it", HI, new ChatModels.Job(null, true)).status);
        assertEquals(200, host.run("gemma-4-e4b-it", HI, false, null).status);
        assertEquals("the owner had the turn", 200, host.runOther("gemma-4-e4b-it", HI, new ChatModels.Job(null, true)).status);
    }

    /** Requests of other owners that come all the time while the endpoint has the next turn: none of them holds the engine, not even for a moment. */
    @Test public void requestsOfOtherOwnersDoNotTakeTheEndpointsTurn() throws Exception {
        host(1, 60, (p, c) -> engine);
        for (int round = 0; round < 1000; round++) {
            engine.started = new CountDownLatch(1);
            engine.gate = new CountDownLatch(1);
            Future<ChatModels.Result> running = pool.submit(() -> host.runOther("gemma-4-e4b-it", HI, new ChatModels.Job(null, true)));
            assertTrue(engine.started.await(5, TimeUnit.SECONDS));
            assertEquals(503, host.run("gemma-4-e4b-it", HI, false, null).status);
            AtomicBoolean stop = new AtomicBoolean();
            List<Future<?>> more = new ArrayList<>();
            for (int i = 0; i < 3; i++) more.add(pool.submit(() -> {
                while (!stop.get()) host.runOther("gemma-4-e4b-it", HI, new ChatModels.Job(null, true));
                return null;
            }));
            try {
                engine.gate.countDown();
                assertEquals(200, running.get(10, TimeUnit.SECONDS).status);
                assertEquals("round " + round, 200, host.run("gemma-4-e4b-it", HI, false, null).status);
            } finally {
                stop.set(true);
            }
            for (Future<?> f : more) f.get(10, TimeUnit.SECONDS);
        }
    }

    @Test public void theLogHasNoTextOfAnotherOwner() throws Exception {
        host(1, 60, (p, c) -> engine);
        assertEquals(200, host.runOther("gemma-4-e4b-it", ask("my secret question", 0), new ChatModels.Job(null, true)).status);
        assertEquals(400, host.runOther("gemma-4-e4b-it", "{\"messages\":[{\"role\":\"secret\"}]}".getBytes(StandardCharsets.UTF_8), new ChatModels.Job(null, true)).status);
        assertTrue(log.toString(), log.toString().contains("sealed, answer 1 tok"));
        assertFalse(log.toString(), log.toString().contains("secret") || log.toString().contains("hello"));
    }

    static ModelPackage pkg(String id) throws Exception { return pkg(ChatPackageTest.chat().put("id", id)); }

    /** A hub job waits behind another one when the list names its model: it is refused, and the engine lock is free after it. */
    @Test public void aJobWaitingWhenItsModelIsRevokedLeavesTheEngineToTheOthers() throws Exception {
        boolean[] listed = {false};
        FakeEngine other = new FakeEngine();
        host = new ChatHost(List.of(pkg("m"), pkg("other")), new ChatModels.Options(1, 18089, new File("/nope"), 60,
                (id, v) -> listed[0] && id.equals("m")), log::add, (p, c) -> p.id().equals("m") ? engine : other);
        host.load();
        host.awaitLoaded(5000);
        engine.gate = new CountDownLatch(1);
        Future<ChatModels.Result> first = pool.submit(() -> host.run("m", HI, new ChatModels.Job(null)));
        assertTrue(engine.started.await(5, TimeUnit.SECONDS));
        Future<ChatModels.Result> waiting = pool.submit(() -> host.run("m", HI, new ChatModels.Job(null)));
        while (host.waiting() < 1) Thread.sleep(5);
        listed[0] = true;
        assertEquals(503, host.run("m", HI, false, null).status); // queues the unload
        Thread.sleep(500); // the waiting job asks for the lock in slices, so the unload is now ahead of it
        engine.gate.countDown();
        assertEquals(200, first.get(5, TimeUnit.SECONDS).status);
        assertEquals(503, waiting.get(5, TimeUnit.SECONDS).status);
        assertEquals(200, host.run("other", HI, false, null).status);
        pool.submit(host::close).get(5, TimeUnit.SECONDS);
        assertTrue(other.closed);
    }

    /** Settings changed twice while a model loads, by a load that does not look at the interrupt: still one at a time. */
    @Test public void closeWaitsForALoadInProgress() throws Exception {
        java.util.concurrent.atomic.AtomicInteger loading = new java.util.concurrent.atomic.AtomicInteger(), most = new java.util.concurrent.atomic.AtomicInteger();
        for (int i = 0; i < 3; i++) {
            FakeEngine e = new FakeEngine();
            CountDownLatch began = new CountDownLatch(1);
            host = new ChatHost(List.of(pkg("m")), new ChatModels.Options(1, 18089, new File("/nope"), 60), log::add, (p, c) -> {
                most.accumulateAndGet(loading.incrementAndGet(), Math::max);
                began.countDown();
                long end = System.nanoTime() + TimeUnit.MILLISECONDS.toNanos(300);
                while (System.nanoTime() < end) try { Thread.sleep(10); } catch (InterruptedException x) { /* goes on */ }
                loading.decrementAndGet();
                return e;
            });
            host.load();
            assertTrue(began.await(5, TimeUnit.SECONDS));
            host.close();
            assertTrue("an engine that came too late is closed", e.closed);
        }
        assertEquals(1, most.get());
        assertTrue(log.toString(), log.isEmpty()); // neither loaded nor failed
    }

    @Test public void aModelRevokedWhileItLoadsStaysRevoked() throws Exception {
        CountDownLatch began = new CountDownLatch(1), go = new CountDownLatch(1);
        host = new ChatHost(List.of(pkg("m")), new ChatModels.Options(1, 18089, new File("/nope"), 60, (id, v) -> true), log::add, (p, c) -> {
            began.countDown();
            try { go.await(); } catch (InterruptedException x) { throw new IllegalStateException(x); }
            return engine;
        });
        host.load();
        assertTrue(began.await(5, TimeUnit.SECONDS));
        assertEquals(503, host.run("m", HI).status);
        go.countDown();
        for (int i = 0; i < 1000 && !engine.closed; i++) Thread.sleep(5);
        assertTrue(engine.closed);
        assertEquals("revoked", host.status().get(0).state);
    }

    /** The engine's facts are read for the log before a request can reach it (one may change them while it runs). */
    @Test public void theLoadLineIsReadBeforeTheModelServes() throws Exception {
        List<String> states = Collections.synchronizedList(new ArrayList<>());
        host(1, 60, (p, c) -> new FakeEngine() {
            @Override public String info() { states.add(host.status().get(0).state); return null; }
        });
        for (int i = 0; i < 1000 && log.isEmpty(); i++) Thread.sleep(5);
        assertTrue(log.get(0), log.get(0).startsWith("chat model gemma-4-e4b-it loaded in "));
        assertEquals(java.util.Arrays.asList("loading", "loading"), states);
    }

    @Test public void aTooLongAnswerIsCancelledWith504() throws Exception {
        host(1, 1, (p, c) -> engine);
        engine.gate = new CountDownLatch(1);
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI);
        assertEquals(504, r.status);
        assertTrue(engine.cancelled);
        assertNull(r.usage);
    }

    @Test public void aJobStreamsItsChunksAndKeepsTheLastDecodeSpeed() throws Exception {
        host(1, 60, (p, c) -> engine);
        assertTrue(host.streams());
        assertTrue(Double.isNaN(host.status().get(0).lastTokensPerSecond));
        List<String> got = Collections.synchronizedList(new ArrayList<>());
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI, new ChatModels.Job(got::add));
        assertEquals(200, r.status);
        assertEquals(List.of(CHUNKS), got);
        assertEquals(1, r.usage.getInt("output_tokens"));
        ChatModels.Status st = host.status().get(0);
        assertEquals("loaded", st.state);
        assertEquals(4096, st.contextSize);
        assertEquals(12.5, st.lastTokensPerSecond, 1e-9);
        // without a sink: one piece, no chunks
        assertEquals(200, host.run("gemma-4-e4b-it", HI, new ChatModels.Job(null)).status);
    }

    @Test public void aHubCancelStopsTheRunningAnswerWith499() throws Exception {
        host(1, 60, (p, c) -> engine);
        engine.gate = new CountDownLatch(1);
        ChatModels.Job job = new ChatModels.Job(c -> true);
        Future<ChatModels.Result> run = pool.submit(() -> host.run("gemma-4-e4b-it", HI, job));
        assertTrue(engine.started.await(5, TimeUnit.SECONDS));
        job.cancel();
        ChatModels.Result r = run.get(5, TimeUnit.SECONDS);
        assertEquals(499, r.status);
        assertTrue(r.json, r.json.contains("cancelled"));
        assertTrue(engine.cancelled);
        engine.cancelled = false;
        engine.gate = null;
        ChatModels.Job done = new ChatModels.Job(null);
        assertEquals("the engine is free again", 200, host.run("gemma-4-e4b-it", HI, done).status);
        done.cancel(); // after its answer: never reaches the engine (or a later request)
        assertTrue(!engine.cancelled);
    }

    @Test public void aSinkThatStopsCancelsTheAnswer() throws Exception {
        host(1, 60, (p, c) -> engine);
        int[] n = {0};
        ChatModels.Result r = host.run("gemma-4-e4b-it", HI, new ChatModels.Job(c -> ++n[0] < 2));
        assertEquals(499, r.status);
        assertEquals(2, n[0]);
    }

    @Test public void aCancelledJobNeverReachesTheEngineAndAQueuedOneLeavesTheQueue() throws Exception {
        host(1, 60, (p, c) -> engine);
        ChatModels.Job early = new ChatModels.Job(null);
        early.cancel();
        assertEquals(499, host.run("gemma-4-e4b-it", HI, early).status);
        assertTrue(engine.requests.isEmpty());
        engine.gate = new CountDownLatch(1);
        Future<ChatModels.Result> first = pool.submit(() -> host.run("gemma-4-e4b-it", HI));
        assertTrue(engine.started.await(5, TimeUnit.SECONDS));
        ChatModels.Job queued = new ChatModels.Job(null);
        Future<ChatModels.Result> waits = pool.submit(() -> host.run("gemma-4-e4b-it", HI, queued));
        long end = System.currentTimeMillis() + 5000;
        while (host.waiting() < 1 && System.currentTimeMillis() < end) Thread.sleep(5);
        queued.cancel();
        assertEquals(499, waits.get(2, TimeUnit.SECONDS).status);
        assertEquals(0, host.waiting());
        engine.gate.countDown();
        assertEquals(200, first.get(5, TimeUnit.SECONDS).status);
        assertEquals(1, engine.requests.size());
    }

    @Test public void decodeSpeedComesFromTheTimings() {
        assertEquals(12.5, ChatRequest.decodeSpeed(ANSWER, Double.NaN), 1e-9);
        assertEquals(3.0, ChatRequest.decodeSpeed("{\"timings\":{\"predicted_n\":0,\"predicted_per_second\":0}}", 3.0), 1e-9);
        assertEquals(3.0, ChatRequest.decodeSpeed("not json", 3.0), 1e-9);
    }

    @Test public void theLoadLineNamesTheTunersChoice() {
        ChatHost.Engine tuned = new FakeEngine() {
            @Override public String info() { return "{\"threads\":2,\"tune\":{\"allowedCpus\":\"0-7\",\"chosen\":\"2 threads on 6-7\"}}"; }
        };
        assertEquals(", 2 threads on 6-7 (tuned, CPUs 0-7)", ChatHost.threadsNote(tuned));
        assertEquals("", ChatHost.threadsNote(new FakeEngine()));
        ChatHost.Engine split = new FakeEngine() {
            @Override public String info() { return "{\"tune\":{\"allowedCpus\":\"0-5\",\"chosen\":\"2 threads on 4-5\",\"chosenPrompt\":\"4 threads\"}}"; }
        };
        assertEquals(", 2 threads on 4-5, prompt 4 threads (tuned, CPUs 0-5)", ChatHost.threadsNote(split));
        ChatHost.Engine broken = new FakeEngine() { @Override public String info() { return "not json"; } };
        assertEquals("", ChatHost.threadsNote(broken));
    }

    @Test public void theLoadLineSaysWhetherTheDrafterRuns() {
        ChatHost.Engine on = new FakeEngine() { @Override public String info() { return "{\"mtp\":\"on\",\"mtpDraft\":3}"; } };
        assertEquals(", MTP draft 3", ChatHost.mtpNote(on));
        ChatHost.Engine off = new FakeEngine() { @Override public String info() { return "{\"mtp\":\"off: the drafter does not fit this model\"}"; } };
        assertEquals(", MTP off: the drafter does not fit this model", ChatHost.mtpNote(off));
        assertEquals("", ChatHost.mtpNote(new FakeEngine()));
    }

    @Test public void theDrafterComesFromThePackageAndIsLeftOutWhenMemoryIsTight() throws Exception {
        File dir = java.nio.file.Files.createTempDirectory("mtp").toFile();
        File d = new File(dir, "mtp.gguf");
        java.nio.file.Files.write(d.toPath(), new byte[3 << 20]); // 3 MB
        JSONObject m = ChatPackageTest.chat().put("files", new org.json.JSONArray().put(new JSONObject().put("name", "mtp.gguf").put("sha256", "c".repeat(64))))
                .put("llm", new JSONObject().put("mtp", "mtp.gguf").put("mtpDraft", 2));
        ModelPackage p = new ModelPackage(ModelManifest.parse(m.toString()), dir, null);
        String[] why = new String[1];
        LlamaEngine.Drafter got = ChatHost.drafter(p, 4096, why);
        assertEquals(d, got.file);
        assertEquals("c".repeat(64), got.sha256);
        assertEquals(2, got.draft);
        assertNull(why[0]);
        // the drafter's size plus the headroom must be free; unknown memory: try it (the engine falls back on its own)
        assertNull(ChatHost.drafter(p, 3 + ChatHost.MTP_HEADROOM_MB - 1, why));
        assertEquals("MTP drafter off: memory is tight (514 MB available, it needs 515 MB)", why[0]);
        why[0] = null;
        assertNotNull(ChatHost.drafter(p, 3 + ChatHost.MTP_HEADROOM_MB, why));
        assertNotNull(ChatHost.drafter(p, -1, why));
        assertNull(why[0]);
        assertNull(ChatHost.drafter(pkg(ChatPackageTest.chat()), 4096, why)); // no drafter in the package
        d.delete(); dir.delete();
    }

    @Test public void memAvailableComesFromProcMeminfo() {
        assertEquals(2048, ChatHost.memAvailableMB("MemTotal:       11734380 kB\nMemFree:          300000 kB\nMemAvailable:    2097152 kB\n"));
        assertEquals(-1, ChatHost.memAvailableMB("MemTotal: 1 kB\n"));
        assertEquals(-1, ChatHost.memAvailableMB("MemAvailable: lots kB\n"));
    }

    @Test public void theJobLineCountsTakenDraftsButNotForASealedJob() {
        String out = "{\"usage\":{\"prompt_tokens\":449},\"timings\":{\"cache_n\":400,\"prompt_n\":49,\"prompt_per_second\":61.24,\"ttft_ms\":1310,"
                + "\"predicted_n\":120,\"predicted_per_second\":13.5,\"total_ms\":10512,\"draft_n\":90,\"draft_n_accepted\":54}}";
        assertEquals("hub, prompt 449 tok (cached 400, read 49 at 61.2 tok/s), first token 1.31 s, answer 120 tok at 13.5 tok/s, total 10.5 s, drafts 54 of 90 taken",
                ChatRequest.jobLine(out, "hub"));
        assertEquals("sealed, answer 120 tok at 13.5 tok/s, total 10.5 s", ChatRequest.jobLine(out, "sealed"));
    }
}
