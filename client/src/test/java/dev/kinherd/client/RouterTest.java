// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.graphics.Bitmap;

import org.junit.Test;

import java.io.IOException;
import java.net.SocketTimeoutException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

public class RouterTest {
    /** Scriptable transport: a model list (id → version@location), failure switches and call counters. */
    static class Fake implements Transport {
        final Path path;
        final String label;
        final Map<String, String> models = Collections.synchronizedMap(new java.util.LinkedHashMap<>());
        volatile String unavailable;
        volatile boolean listFails, runFails;
        volatile GatewayException listError, runError;
        volatile String servedVersion;
        final AtomicInteger lists = new AtomicInteger(), runs = new AtomicInteger();

        Fake(Path path, String label) { this.path = path; this.label = label; }

        Fake with(String id, String version, String location) { models.put(id, version + "@" + location); return this; }

        @Override public Path path() { return path; }
        @Override public String label() { return label; }
        @Override public String unavailableReason() { return unavailable; }

        @Override public List<ModelInfo> models() throws IOException {
            lists.incrementAndGet();
            if (listFails) throw new SocketTimeoutException("connect timed out");
            if (listError != null) throw listError;
            List<ModelInfo> out = new ArrayList<>();
            synchronized (models) {
                for (Map.Entry<String, String> e : models.entrySet()) {
                    String[] v = e.getValue().split("@");
                    out.add(new ModelInfo(e.getKey(), v[0], null, "image-embedding", "loaded", "gpu", v[1], path, label));
                }
            }
            return out;
        }

        @Override public Result run(String id, Bitmap b) throws IOException {
            runs.incrementAndGet();
            if (runFails) throw new GatewayException("busy", 429, "queue full");
            if (runError != null) throw runError;
            String v = models.get(id);
            if (v == null) throw new GatewayException("model_not_found", 404, "no " + id);
            String version = servedVersion != null ? servedVersion : v.split("@")[0];
            return new Result(new float[]{1, 0}, null, id, version, "gpu", label, null, path, label, 5);
        }

        @Override public void close() {}
    }

    private final AtomicLong now = new AtomicLong(1_000);
    private final Fake ipc = new Fake(Path.IPC, "ipc"), tv = new Fake(Path.RELAY, "https://192.168.100.2:8443"),
            mac = new Fake(Path.RELAY, "https://192.168.100.9:8443");

    private Router router(Fallback fb, Map<String, String> versions) {
        return new Router(List.of(ipc, tv, mac), fb, versions, now::get, 30_000, 30_000, 300_000);
    }

    private Router router() { return router(null, Collections.emptyMap()); }

    @Test public void prefersSameDeviceIpcAndCachesIt() throws Exception {
        ipc.with("clip", "1", "local");
        tv.with("clip", "1", "local");
        Router r = router();
        Result res = r.run("clip", null);
        assertEquals(Path.IPC, res.path());
        assertEquals(Path.IPC, r.cachedPath("clip"));
        r.run("clip", null);
        assertEquals(1, ipc.lists.get()); // second run uses the cache, no new listing
        assertEquals(0, tv.runs.get());
    }

    @Test public void usesLanWhenGatewayAppMissingOrLacksModel() throws Exception {
        ipc.unavailable = "gateway app not installed";
        tv.with("clip", "1", "local");
        Router r = router();
        assertEquals("https://192.168.100.2:8443", r.run("clip", null).gateway());
        ipc.unavailable = null;
        ipc.with("pets", "1", "local");
        r.invalidateAll();
        assertEquals(Path.RELAY, r.run("clip", null).path()); // ipc is up but has no clip
    }

    @Test public void versionRequirementSkipsMismatchedGateways() throws Exception {
        ipc.with("clip", "1", "local");
        tv.with("clip", "2", "local");
        Router r = router(null, Map.of("clip", "2"));
        Result res = r.run("clip", null);
        assertEquals(Path.RELAY, res.path());
        assertEquals("2", res.modelVersion());
        tv.servedVersion = "3"; // gateway updated behind our back: the result check catches it
        try { r.run("clip", null); fail(); }
        catch (GatewayUnavailableException e) {
            assertTrue(e.getMessage(), e.getMessage().contains("has version 1, 2 required"));
            assertTrue(e.getMessage(), e.getMessage().contains("version_mismatch"));
        }
    }

    @Test public void failureInvalidatesCacheAndFallsThrough() throws Exception {
        ipc.with("clip", "1", "local");
        tv.with("clip", "1", "local");
        Router r = router();
        assertEquals(Path.IPC, r.run("clip", null).path());
        ipc.runFails = true;
        Result res = r.run("clip", null);
        assertEquals(Path.RELAY, res.path());
        assertEquals("https://192.168.100.2:8443", r.cachedLabel("clip"));
        ipc.runFails = false;
        assertEquals(Path.IPC, r.run("clip", null).path());  // IPC is always tried first: back on the nearest path
        r.invalidateAll();
        assertEquals(Path.IPC, r.run("clip", null).path());
    }

    @Test public void installedCopiesBeatForwardedOnes() throws Exception {
        ipc.with("clip", "1", "peer:tv");  // the phone's gateway would forward to the TV
        tv.with("clip", "1", "local");     // the TV has it itself
        assertEquals(Path.RELAY, router().run("clip", null).path());
        tv.models.clear();
        Router r = router();
        assertEquals(Path.IPC, r.run("clip", null).path()); // forwarding is still better than nothing
    }

    @Test public void fallbackWhenNoGatewayCanServe() throws Exception {
        ipc.unavailable = "gateway app not installed";
        tv.listFails = true;
        Router r = router((id, b) -> Result.ofEmbedding(id, "1", new float[]{0.5f}, "app-cpu"), Collections.emptyMap());
        Result res = r.run("clip", null);
        assertEquals(Path.FALLBACK, res.path());
        assertEquals("app", res.servedBy());
        assertNull(r.cachedPath("clip")); // fallback is never cached: gateways are retried next time
    }

    @Test public void clearExceptionWithoutFallback() throws Exception {
        ipc.unavailable = "gateway app not installed";
        tv.listFails = true;
        mac.with("pets", "1", "local");
        try { router().run("clip", null); fail(); }
        catch (GatewayUnavailableException e) {
            assertEquals("clip", e.modelId);
            assertEquals(4, e.attempts.size());
            assertEquals("ipc: gateway app not installed", e.attempts.get(0));
            assertTrue(e.attempts.get(1).contains("unreachable (connect timed out)"));
            assertTrue(e.attempts.get(2).endsWith("model not available"));
            assertEquals("fallback: none set", e.attempts.get(3));
        }
    }

    private static GatewayUnavailableException unavailable(Router r) throws Exception {
        try { r.run("clip", null); } catch (GatewayUnavailableException e) { return e; }
        throw new AssertionError("the run was served");
    }

    @Test public void aWrongKeyIsRefusedNotUnreachable() throws Exception {
        ipc.unavailable = "gateway app not installed";
        tv.listError = new GatewayException("unauthorized", 401, "bad key");
        mac.listFails = true;
        Router r = router();
        for (int i = 0; i < 2; i++) { // the second time from the cached listing
            GatewayUnavailableException e = unavailable(r);
            assertEquals("unauthorized", e.code());
            assertEquals(401, e.status());
            assertSame(tv.listError, e.getCause());
            assertEquals("https://192.168.100.2:8443: refused (unauthorized (401): bad key)", e.attempts.get(1));
            assertEquals("https://192.168.100.9:8443: unreachable (connect timed out)", e.attempts.get(2));
        }
        assertEquals(1, tv.lists.get());
        try { r.models(); fail(); }
        catch (GatewayUnavailableException e) { assertEquals(401, e.status()); assertSame(tv.listError, e.getCause()); }
    }

    @Test public void theRefusalOfARunIsOnTheException() throws Exception {
        tv.with("clip", "1", "local");
        for (GatewayException refusal : List.of(new GatewayException("not_local", 409, "local only"),
                new GatewayException("sealing_required", 412, "sealed requests only"))) {
            tv.runError = refusal;
            GatewayUnavailableException e = unavailable(router());
            assertEquals(refusal.code, e.code());
            assertEquals(refusal.status, e.status());
            assertSame(refusal, e.getCause());
        }
    }

    @Test public void noErrorAnswerMeansNoCode() throws Exception {
        tv.listFails = true;
        GatewayUnavailableException e = unavailable(router());
        assertNull(e.code());
        assertEquals(0, e.status());
        assertNull(e.getCause());
    }

    @Test public void aFailedFallbackIsTheCauseAndTheRefusalStaysReadable() throws Exception {
        tv.with("clip", "1", "local").runError = new GatewayException("not_local", 409, "local only");
        IllegalStateException broken = new IllegalStateException("no local model");
        GatewayUnavailableException e = unavailable(router((id, b) -> { throw broken; }, Collections.emptyMap()));
        assertSame(broken, e.getCause());
        assertEquals("not_local", e.code());
        assertEquals(409, e.status());
        tv.runError = new PaymentRequiredException("insufficient_credits", "empty");
        assertEquals(402, unavailable(router((id, b) -> { throw broken; }, Collections.emptyMap())).status());
    }

    @Test public void unreachableGatewayIsNotReprobedUntilTtlOrNetworkChange() throws Exception {
        tv.listFails = true;
        mac.with("clip", "1", "local");
        Router r = router();
        r.run("clip", null);
        mac.runFails = true;
        try { r.run("clip", null); fail(); } catch (GatewayUnavailableException expected) {}
        assertEquals(1, tv.lists.get()); // negative cache
        now.addAndGet(30_001);
        try { r.run("clip", null); fail(); } catch (GatewayUnavailableException expected) {}
        assertEquals(2, tv.lists.get());
        r.invalidateAll();
        try { r.run("clip", null); fail(); } catch (GatewayUnavailableException expected) {}
        assertEquals(3, tv.lists.get());
    }

    @Test public void chosenPathExpiresSoANearerOneIsFound() throws Exception {
        tv.with("clip", "1", "local");
        Router r = router();
        assertEquals(Path.RELAY, r.run("clip", null).path());
        ipc.with("clip", "1", "local");
        now.addAndGet(300_001);
        assertEquals(Path.IPC, r.run("clip", null).path());
    }

    @Test public void modelsMergesNearestFirst() throws Exception {
        ipc.with("clip", "1", "local").with("yolo", "3", "peer:tv");
        tv.with("yolo", "3", "local").with("clip", "1", "local").with("pets", "2", "local");
        List<ModelInfo> m = router().models();
        assertEquals(3, m.size());
        assertEquals("clip", m.get(0).id);
        assertEquals(Path.IPC, m.get(0).path);
        ModelInfo yolo = m.stream().filter(x -> x.id.equals("yolo")).findFirst().get();
        assertTrue(yolo.isLocal());
        assertEquals(Path.RELAY, yolo.path);
        ipc.unavailable = "x"; tv.listFails = true; mac.listFails = true;
        try { router().models(); fail(); } catch (GatewayUnavailableException expected) {}
    }

    @Test public void concurrentRunsAreSafe() throws Exception {
        ipc.with("clip", "1", "local");
        tv.with("clip", "1", "local");
        Router r = router();
        ExecutorService ex = Executors.newFixedThreadPool(8);
        CountDownLatch go = new CountDownLatch(1);
        List<Future<Result>> fs = new ArrayList<>();
        for (int i = 0; i < 200; i++) {
            int n = i;
            fs.add(ex.submit(() -> {
                go.await();
                if (n % 50 == 0) r.invalidateAll();
                ipc.runFails = n % 7 == 0;
                return r.run("clip", null);
            }));
        }
        go.countDown();
        for (Future<Result> f : fs) assertEquals("clip", f.get(10, TimeUnit.SECONDS).modelId());
        ex.shutdown();
    }

    @Test public void interruptStopsInsteadOfFallingThrough() throws Exception {
        Fake stuck = new Fake(Path.IPC, "ipc") {
            @Override public Result run(String id, Bitmap b) throws IOException { throw new java.io.InterruptedIOException("interrupted"); }
        }.with("clip", "1", "local");
        tv.with("clip", "1", "local");
        Router r = new Router(List.of(stuck, tv), null, new HashMap<>(), now::get, 30_000, 30_000, 300_000);
        try { r.run("clip", null); fail(); } catch (java.io.InterruptedIOException e) { assertSame(java.io.InterruptedIOException.class, e.getClass()); }
        assertEquals(0, tv.runs.get());
    }
}
