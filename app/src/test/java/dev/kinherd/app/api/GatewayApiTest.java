// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import android.graphics.Bitmap;

import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.ByteArrayInputStream;
import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

public class GatewayApiTest {
    static final String MAC = "m".repeat(40), HA = "h".repeat(40), LIMITED = "l".repeat(40);
    static final String LAN = "192.168.100.10";

    private final AtomicLong now = new AtomicLong(0);
    private final List<AuditLog.Entry> audit = Collections.synchronizedList(new ArrayList<>());
    private final Metrics metrics = new Metrics();
    private volatile CountDownLatch gate, started;
    private ModelScheduler sched;
    private GatewayApi api;

    public static ModelPackage pkg(String id, boolean embedding) throws Exception {
        JSONObject in = new JSONObject().put("kind", "image").put("size", 4).put("preprocess", "resize").put("layout", "NHWC");
        if (embedding) in.put("dtype", "float32").put("mean", new JSONArray("[0,0,0]")).put("std", new JSONArray("[1,1,1]"));
        else in.put("dtype", "uint8");
        JSONObject out = embedding ? new JSONObject().put("kind", "embedding").put("dim", 2)
                : new JSONObject().put("kind", "labels").put("labels", "l.txt").put("topK", 2);
        JSONObject o = new JSONObject().put("schema", 1).put("id", id).put("version", "7")
                .put("task", embedding ? "image-embedding" : "image-classification").put("file", "m.tflite")
                .put("sha256", "0".repeat(64)).put("runtime", "litert").put("accelerators", new JSONArray().put("cpu"))
                .put("input", in).put("output", out).put("memoryMB", 10);
        return new ModelPackage(ModelManifest.parse(o.toString()), new File("/x"), embedding ? null : List.of("cat", "dog"));
    }

    @Before public void setUp() throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        pk.put("clip", pkg("clip", true));
        pk.put("pets", pkg("pets", false));
        RunnerSelector sel = new RunnerSelector((p, acc) -> new ModelRunner() {
            @Override public void load() {}
            @Override public RunResult run(Bitmap b) throws Exception {
                if (started != null) started.countDown();
                if (gate != null) gate.await(5, TimeUnit.SECONDS);
                if (p.manifest.output.kind == ModelManifest.Output.Kind.EMBEDDING) return RunResult.embedding(new float[]{0.6f, 0.8f});
                return RunResult.labels(List.of(new RunResult.Label("dog", 0.9f), new RunResult.Label("cat", 0.1f)));
            }
            @Override public void unload() {}
            @Override public String backend() { return "fake-cpu"; }
        });
        sched = new ModelScheduler(pk, sel, new ModelScheduler.Options(1, 0, 1000), now::get, b -> {}, (i, m) -> {});
        JSONObject toks = new JSONObject().put(MAC, "mac")
                .put(HA, new JSONObject().put("client", "ha").put("models", new JSONArray().put("pets")))
                .put(LIMITED, new JSONObject().put("client", "slow").put("ratePerMinute", 2));
        ImageDecoder dec = (bytes, max) -> {
            if (new String(bytes, StandardCharsets.UTF_8).startsWith("bad")) throw new IOException("not a decodable image");
            return null; // fake runners ignore the bitmap
        };
        Map<String, String> rejected = new HashMap<>();
        rejected.put("broken", "manifest.json missing");
        api = new GatewayApi(new GatewayApi.Settings("pixel-test", "0.2", null, 100, 1024, 5), TokenStore.parse(toks, 120),
                new RateLimiter(now::get), sched, dec, metrics, audit::add, now::get, rejected);
    }

    @After public void tearDown() { sched.shutdown(); }

    private ApiResponse call(String method, String path, String token, String body) { return call(method, path, token, body, LAN); }

    private ApiResponse call(String method, String path, String token, String body, String ip) {
        Map<String, String> h = new HashMap<>();
        if (token != null) h.put("authorization", "Bearer " + token);
        byte[] b = body == null ? new byte[0] : body.getBytes(StandardCharsets.UTF_8);
        if (body != null) h.put("content-length", String.valueOf(b.length));
        return api.handle(new ApiRequest(method, path, h, ip, new ByteArrayInputStream(b)));
    }

    private static JSONObject json(ApiResponse r) throws Exception { return new JSONObject(r.body); }

    private static void assertError(ApiResponse r, int status, String code) throws Exception {
        assertEquals(r.body, status, r.status);
        JSONObject e = json(r).getJSONObject("error");
        assertEquals(code, e.getString("code"));
        assertFalse(e.getString("message").isEmpty());
        assertEquals(1, json(r).length());
    }

    @Test public void livezNeedsNoTokenButLan() throws Exception {
        ApiResponse r = call("GET", "/livez", null, null);
        assertEquals(200, r.status);
        assertEquals("{\"ok\":true}", r.body);
        assertError(call("GET", "/livez", null, null, "8.8.8.8"), 403, "forbidden");
    }

    @Test public void everythingElseNeedsAToken() throws Exception {
        for (String p : new String[]{"/health", "/metrics", "/v1/models"}) {
            ApiResponse r = call("GET", p, null, null);
            assertError(r, 401, "unauthorized");
            assertEquals("Bearer", r.headers().get("WWW-Authenticate"));
        }
        assertError(call("GET", "/health", "x".repeat(40), null), 401, "unauthorized");
    }

    @Test public void health() throws Exception {
        JSONObject o = json(call("GET", "/health", MAC, null));
        assertTrue(o.getBoolean("ok"));
        assertEquals("pixel-test", o.getString("name"));
        assertEquals(2, o.getJSONObject("models").getInt("installed"));
        assertEquals(1, o.getJSONObject("models").getInt("rejected"));
        assertEquals("clip", o.getString("model"));
    }

    @Test public void modelsAreFilteredByScope() throws Exception {
        JSONObject all = json(call("GET", "/v1/models", MAC, null));
        assertEquals(2, all.getJSONArray("models").length());
        JSONObject clip = all.getJSONArray("models").getJSONObject(0);
        assertEquals("clip", clip.getString("id"));
        assertEquals("7", clip.getString("version"));
        assertEquals("image-embedding", clip.getString("task"));
        assertEquals("unloaded", clip.getString("state"));
        assertTrue(clip.isNull("backend"));
        assertEquals("embedding 2", clip.getString("output"));
        assertEquals("broken", all.getJSONArray("rejected").getJSONObject(0).getString("dir"));
        JSONObject ha = json(call("GET", "/v1/models", HA, null));
        assertEquals(1, ha.getJSONArray("models").length());
        assertEquals("pets", ha.getJSONArray("models").getJSONObject(0).getString("id"));
        assertEquals("pets", json(call("GET", "/v1/models/pets", HA, null)).getString("id"));
        assertError(call("GET", "/v1/models/clip", HA, null), 404, "model_not_found");
    }

    @Test public void runEmbedding() throws Exception {
        ApiResponse r = call("POST", "/v1/models/clip/run", MAC, "jpegbytes");
        assertEquals(200, r.status);
        JSONObject o = json(r);
        assertEquals("clip", o.getJSONObject("model").getString("id"));
        assertEquals("7", o.getJSONObject("model").getString("version"));
        assertEquals(2, o.getJSONObject("output").getJSONArray("embedding").length());
        assertEquals("fake-cpu", o.getString("backend"));
        assertEquals("pixel-test", o.getString("servedBy"));
        assertTrue(o.has("ms"));
        JSONObject t = o.getJSONObject("timings");
        for (String k : new String[]{"decode", "queue", "load", "invoke", "total"}) assertTrue(k, t.has(k));
        assertFalse(json(call("POST", "/v1/models/clip/run", MAC, "jpegbytes")).getJSONObject("timings").has("load")); // first run only
        assertFalse(o.has("embedding")); // legacy fields only on /v1/embed
        assertEquals("loaded", json(call("GET", "/v1/models/clip", MAC, null)).getString("state"));
    }

    @Test public void runLabels() throws Exception {
        JSONObject o = json(call("POST", "/v1/models/pets/run", HA, "jpeg"));
        JSONArray l = o.getJSONObject("output").getJSONArray("labels");
        assertEquals("dog", l.getJSONObject(0).getString("label"));
        assertEquals(0.9, l.getJSONObject(0).getDouble("score"), 1e-6);
        assertError(call("POST", "/v1/models/clip/run", HA, "jpeg"), 404, "model_not_found");
    }

    @Test public void legacyEmbedAlias() throws Exception {
        JSONObject o = json(call("POST", "/v1/embed", MAC, "jpeg"));
        assertEquals("clip", o.getJSONObject("model").getString("id"));
        assertEquals(2, o.getInt("dim"));
        assertEquals(0.6, o.getJSONArray("embedding").getDouble(0), 1e-6);
        assertError(call("POST", "/v1/embed", HA, "jpeg"), 404, "model_not_found"); // HA may only use pets
    }

    @Test public void bodyErrors() throws Exception {
        assertError(call("POST", "/v1/models/clip/run", MAC, null), 411, "length_required");
        assertError(call("POST", "/v1/models/clip/run", MAC, "x".repeat(101)), 413, "payload_too_large");
        assertError(call("POST", "/v1/models/clip/run", MAC, "bad image"), 415, "unsupported_media_type");
        Map<String, String> h = new HashMap<>();
        h.put("authorization", "Bearer " + MAC);
        h.put("content-length", "50");
        assertError(api.handle(new ApiRequest("POST", "/v1/models/clip/run", h, LAN, new ByteArrayInputStream(new byte[10]))), 400, "bad_request");
    }

    @Test public void routingErrors() throws Exception {
        assertError(call("GET", "/nope", MAC, null), 404, "not_found");
        assertError(call("GET", "/v1/models/missing/run", MAC, null), 404, "model_not_found");
        ApiResponse r = call("GET", "/v1/models/clip/run", MAC, null);
        assertError(r, 405, "method_not_allowed");
        assertEquals("POST", r.headers().get("Allow"));
        assertError(call("POST", "/health", MAC, ""), 405, "method_not_allowed");
    }

    @Test public void busyModelAnswers429() throws Exception {
        gate = new CountDownLatch(1);
        started = new CountDownLatch(1);
        Thread first = new Thread(() -> call("POST", "/v1/models/clip/run", MAC, "a"));
        first.start();
        assertTrue(started.await(5, TimeUnit.SECONDS));
        Thread second = new Thread(() -> call("POST", "/v1/models/clip/run", MAC, "b")); // fills queue of 1
        second.start();
        long deadline = System.currentTimeMillis() + 5000;
        while (sched.status("clip").queueDepth < 1 && System.currentTimeMillis() < deadline) Thread.sleep(5);
        ApiResponse r = call("POST", "/v1/models/clip/run", MAC, "c");
        assertError(r, 429, "busy");
        assertEquals("1", r.headers().get("Retry-After"));
        gate.countDown();
        first.join(5000);
        second.join(5000);
    }

    @Test public void perTokenRateLimit() throws Exception {
        assertEquals(200, call("GET", "/health", LIMITED, null).status);
        assertEquals(200, call("GET", "/health", LIMITED, null).status);
        ApiResponse r = call("GET", "/health", LIMITED, null);
        assertError(r, 429, "rate_limited");
        assertEquals("60", r.headers().get("Retry-After"));
        assertEquals(200, call("GET", "/health", MAC, null).status); // other tokens unaffected
    }

    @Test public void auditAndMetricsNeverContainSecrets() throws Exception {
        call("POST", "/v1/models/clip/run", MAC, "secret-image-bytes");
        call("GET", "/health", null, null, "10.1.2.3");
        assertEquals(2, audit.size());
        AuditLog.Entry a = audit.get(0);
        assertEquals("mac", a.client);
        assertEquals("clip", a.model);
        assertEquals(200, a.status);
        assertEquals(18, a.bytes);
        assertEquals("/v1/models/clip/run", a.endpoint);
        AuditLog.Entry b = audit.get(1);
        assertNull(b.client);
        assertEquals(401, b.status);
        for (AuditLog.Entry e : audit) {
            String line = AuditLog.toJson(e, java.time.Instant.EPOCH);
            assertFalse(line.contains(MAC));
            assertFalse(line.contains("secret-image"));
        }
        ApiResponse m = call("GET", "/metrics", MAC, null);
        assertEquals(200, m.status);
        assertTrue(m.contentType.startsWith("text/plain; version=0.0.4"));
        assertTrue(m.body.contains("aigateway_requests_total{model=\"clip\",status=\"200\"} 1"));
        assertTrue(m.body.contains("aigateway_requests_total{model=\"none\",status=\"401\"} 1"));
        assertTrue(m.body.contains("aigateway_model_loaded{model=\"clip\"} 1"));
        assertFalse(m.body.contains(MAC));
    }

    // ---- same-device IPC entry points ----

    private static JSONObject withoutMs(String body) throws Exception { JSONObject o = new JSONObject(body); o.remove("ms"); o.remove("timings"); return o; }

    @Test public void localModelsMatchesHttpJson() throws Exception {
        assertEquals(call("GET", "/v1/models", MAC, null).body, api.localModels("com.example.app").body);
        AuditLog.Entry e = audit.get(audit.size() - 1);
        assertEquals("com.example.app", e.client);
        assertEquals(GatewayApi.LOCAL_IP, e.ip);
        assertEquals("IPC", e.method);
        assertEquals("/v1/models", e.endpoint);
    }

    @Test public void localRunTakesTheSamePathAsHttp() throws Exception {
        java.util.concurrent.atomic.AtomicInteger made = new java.util.concurrent.atomic.AtomicInteger();
        ApiResponse local = api.localRun("com.example.app", "clip", 640, 480, 640 * 480 * 4, () -> { made.incrementAndGet(); return null; });
        assertEquals(local.body, 200, local.status);
        assertEquals(1, made.get());
        ApiResponse http = call("POST", "/v1/models/clip/run", MAC, "jpegbytes");
        assertEquals(withoutMs(http.body).toString(), withoutMs(local.body).toString());
        AuditLog.Entry e = audit.get(0);
        assertEquals("com.example.app", e.client);
        assertEquals("clip", e.model);
        assertEquals("/v1/models/clip/run", e.endpoint);
        assertEquals(640L * 480 * 4, e.bytes);
        assertTrue(metrics.snapshot().durations.containsKey("clip"));
    }

    @Test public void localRunValidatesPixels() throws Exception {
        GatewayApi.PixelSource never = () -> { throw new AssertionError("must not read pixels of an invalid request"); };
        assertError(api.localRun("a.b", "clip", 4097, 10, Long.MAX_VALUE, never), 400, "bad_request");
        assertError(api.localRun("a.b", "clip", 10, 4097, Long.MAX_VALUE, never), 400, "bad_request");
        assertError(api.localRun("a.b", "clip", 0, 10, 100, never), 400, "bad_request");
        assertError(api.localRun("a.b", "clip", -1, -1, 100, never), 400, "bad_request");
        assertError(api.localRun("a.b", "clip", 100, 100, 100 * 100 * 4 - 1, never), 400, "bad_request");
        assertError(api.localRun("a.b", "missing", 10, 10, 400, never), 404, "model_not_found");
        assertError(api.localRun("a.b", null, 10, 10, 400, never), 404, "model_not_found");
        assertError(api.localRun("a.b", "../etc", 10, 10, 400, never), 404, "model_not_found");
        assertError(api.localRun("a.b", "clip", 10, 10, 400, () -> { throw new IOException("unmappable"); }), 400, "bad_request");
        assertNull(GatewayApi.validatePixels(4096, 4096, 4096L * 4096 * 4));
        assertEquals("/v1/models/?/run", audit.get(7).endpoint); // invalid ids never reach the audit log verbatim
    }

    @Test public void localCallersAreRateLimitedPerPackage() throws Exception {
        GatewayApi slow = new GatewayApi(new GatewayApi.Settings("pixel-test", "0.2", null, 100, 1024, 5, 2),
                TokenStore.parse(new JSONObject().put(MAC, "mac"), 120), new RateLimiter(now::get), sched, (b, m) -> null, metrics,
                audit::add, now::get, null);
        assertEquals(200, slow.localModels("one.app").status);
        assertEquals(200, slow.localModels("one.app").status);
        assertError(slow.localModels("one.app"), 429, "rate_limited");
        assertEquals(200, slow.localModels("other.app").status);
    }
}
