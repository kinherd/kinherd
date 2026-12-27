// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import android.graphics.Bitmap;

import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.config.GatewayConfig.Role;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.peer.NodeRegistrar;
import dev.kinherd.app.peer.Peer;
import dev.kinherd.app.peer.PeerDirectory;
import dev.kinherd.app.peer.PeerTransport;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.security.CallbackToken;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Hub / node roles: a phone hub and a TV node that registers itself with the hub (no static config on the hub
 * besides the node token), joined by an in-memory transport that presents the caller's real source address.
 */
public class RolesTest {
    static final String MAC = "m".repeat(40), TV_NODE = "n".repeat(40), STATIC_HUB = "s".repeat(40), CALLBACK = "c".repeat(64);
    static final String PHONE_IP = "192.168.100.78", TV_IP = "192.168.100.2", MAC_IP = "192.168.100.10";
    static final String PHONE_CERT = "b".repeat(64), TV_CERT = "a".repeat(64);
    static final String HUB_URL = "https://" + PHONE_IP + ":8443", TV_URL = "https://" + TV_IP + ":9443";

    final AtomicLong now = new AtomicLong(1_000_000);
    final List<ModelScheduler> scheds = new ArrayList<>();
    final List<String> sent = Collections.synchronizedList(new ArrayList<>());
    GatewayApi phone, tv;
    PeerDirectory nodes;
    NodeRegistrar registrar;
    ModelScheduler tvSched;

    /** "hub" → the phone (caller = TV), anything else → the TV (caller = phone). */
    final PeerTransport wire = new PeerTransport() {
        @Override public Response send(Peer p, String method, String path, Map<String, String> headers, byte[] body, int timeoutMs) throws IOException {
            sent.add(p.name + " " + method + " " + path);
            Map<String, String> h = new HashMap<>();
            for (Map.Entry<String, String> e : headers.entrySet()) h.put(e.getKey().toLowerCase(Locale.ROOT), e.getValue());
            h.put("authorization", "Bearer " + p.token);
            if (body != null) h.put("content-length", String.valueOf(body.length));
            boolean toHub = "hub".equals(p.name);
            ApiResponse r = (toHub ? phone : tv).handle(new ApiRequest(method, path, h, toHub ? TV_IP : PHONE_IP,
                    new ByteArrayInputStream(body == null ? new byte[0] : body)));
            return new Response(r.status, r.body, r.headers().get("Retry-After"));
        }
    };

    ModelScheduler sched(String... ids) throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        for (String id : ids) pk.put(id, GatewayApiTest.pkg(id, !id.equals("pets")));
        RunnerSelector sel = new RunnerSelector((p, acc) -> new ModelRunner() {
            @Override public void load() {}
            @Override public RunResult run(Bitmap b) {
                if (p.manifest.output.kind == ModelManifest.Output.Kind.EMBEDDING) return RunResult.embedding(new float[]{0.6f, 0.8f});
                return RunResult.labels(List.of(new RunResult.Label("dog", 0.9f)));
            }
            @Override public void unload() {}
            @Override public String backend() { return "fake-npu"; }
        });
        ModelScheduler s = new ModelScheduler(pk, sel, new ModelScheduler.Options(4, 0, 1000), now::get, b -> {}, (i, m) -> {});
        scheds.add(s);
        return s;
    }

    @Before public void setUp() throws Exception {
        ImageDecoder dec = (b, m) -> null;
        nodes = new PeerDirectory(Collections.emptyList(), wire, now::get);
        JSONObject phoneToks = new JSONObject().put(MAC, "mac").put(TV_NODE, new JSONObject().put("client", "tv").put("node", true));
        phone = new GatewayApi(new GatewayApi.Settings("pixel", "0.3", null, 1000, 1024, 5, 120, Role.HUB), TokenStore.parse(phoneToks, 120),
                new RateLimiter(now::get), sched("clip"), dec, new Metrics(), e -> {}, now::get, null,
                new GatewayApi.Peering(nodes, wire, b -> new byte[]{1}, null));
        // The TV also accepts the Mac's token object form, but only a "hub": true token or the callback token gets in.
        JSONObject tvToks = new JSONObject().put(MAC, "mac").put(STATIC_HUB, new JSONObject().put("client", "phone-hub").put("hub", true));
        tvSched = sched("yolo", "pets");
        tv = new GatewayApi(new GatewayApi.Settings("Living Room TV", "0.3", null, 1000, 1024, 5, 120, Role.NODE), TokenStore.parse(tvToks, 120),
                new RateLimiter(now::get), tvSched, dec, new Metrics(), e -> {}, now::get, null, GatewayApi.Peering.NONE);
        CallbackToken cb = CallbackToken.of(CALLBACK, "hub");
        tv.acceptHubToken(cb);
        registrar = new NodeRegistrar(Peer.of("hub", HUB_URL, TV_NODE, PHONE_CERT), wire, now::get, "Living Room TV", "0.3", cb,
                () -> {
                    JSONArray a = new JSONArray();
                    try { for (ModelStatus s : tvSched.snapshot()) a.put(GatewayApi.modelJson(s)); } catch (Exception e) { throw new RuntimeException(e); }
                    return a;
                },
                () -> { try { return new JSONObject().put("memoryBudgetMB", 1000); } catch (Exception e) { throw new RuntimeException(e); } });
    }

    @After public void tearDown() { for (ModelScheduler s : scheds) s.shutdown(); }

    static ApiResponse call(GatewayApi api, String ip, String method, String path, String token, String body) {
        Map<String, String> h = new HashMap<>();
        if (token != null) h.put("authorization", "Bearer " + token);
        byte[] b = body == null ? new byte[0] : body.getBytes(StandardCharsets.UTF_8);
        if (body != null) { h.put("content-length", String.valueOf(b.length)); h.put("content-type", "image/jpeg"); }
        return api.handle(new ApiRequest(method, path, h, ip, new ByteArrayInputStream(b)));
    }

    static JSONObject json(ApiResponse r) throws Exception { return new JSONObject(r.body); }

    static String code(ApiResponse r) throws Exception { return json(r).getJSONObject("error").getString("code"); }

    // ---- node mode gating ----

    @Test public void nodeRefusesClientTokens() throws Exception {
        ApiResponse r = call(tv, MAC_IP, "GET", "/v1/models", MAC, null);
        assertEquals(403, r.status);
        assertTrue(r.body.contains("clients talk to the hub"));
        assertEquals(403, call(tv, MAC_IP, "POST", "/v1/models/yolo/run", MAC, "jpeg").status);
        assertEquals(401, call(tv, MAC_IP, "GET", "/v1/models", "x".repeat(40), null).status);
        assertEquals(200, call(tv, MAC_IP, "GET", "/livez", null, null).status);
    }

    @Test public void nodeServesItsHubOnly() throws Exception {
        for (String tok : new String[]{STATIC_HUB, CALLBACK}) {
            JSONObject m = json(call(tv, PHONE_IP, "GET", "/v1/models", tok, null));
            assertEquals(2, m.getJSONArray("models").length());
            ApiResponse run = call(tv, PHONE_IP, "POST", "/v1/models/pets/run", tok, "jpeg");
            assertEquals(run.body, 200, run.status);
            assertEquals(200, call(tv, PHONE_IP, "GET", "/health", tok, null).status);
            assertEquals(200, call(tv, PHONE_IP, "GET", "/v1/models/yolo", tok, null).status);
        }
    }

    @Test public void nodeHasNoClientFacingExtras() throws Exception {
        for (String p : new String[]{"/v1/embed", "/v1/peers", "/v1/nodes", "/v1/nodes/register", "/v1/peers/refresh"}) {
            ApiResponse r = call(tv, PHONE_IP, p.equals("/v1/nodes") || p.equals("/v1/peers") ? "GET" : "POST", p, STATIC_HUB, "x");
            assertEquals(p, 404, r.status);
        }
    }

    @Test public void nodeStillServesSameDeviceAppsOverIpc() throws Exception {
        // The phone as a node keeps serving its own apps (Example App) over Binder: its models only, never forwarded.
        JSONObject m = json(tv.localModels("com.example.app"));
        assertEquals(2, m.getJSONArray("models").length());
        ApiResponse r = tv.localRun("com.example.app", "yolo", 10, 10, 400, () -> null);
        assertEquals(r.body, 200, r.status);
        assertEquals("Living Room TV", json(r).getString("servedBy"));
        assertEquals(404, tv.localRun("com.example.app", "clip", 10, 10, 400, () -> null).status);
    }

    @Test public void hubTokenFlagMeansNothingOnAHub() throws Exception {
        // The callback token is only honoured in node mode.
        phone.acceptHubToken(CallbackToken.of(CALLBACK, "hub"));
        assertEquals(401, call(phone, MAC_IP, "GET", "/v1/models", CALLBACK, null).status);
    }

    // ---- hub mode gating ----

    @Test public void nodeTokensMayOnlyRegister() throws Exception {
        assertEquals(403, call(phone, TV_IP, "GET", "/v1/models", TV_NODE, null).status);
        assertEquals(403, call(phone, TV_IP, "POST", "/v1/models/clip/run", TV_NODE, "jpeg").status);
        ApiResponse r = call(phone, MAC_IP, "POST", NodeRegistrar.PATH, MAC, "{}");
        assertEquals(403, r.status);
        assertEquals("forbidden", code(r));
    }

    // ---- registration, routing, expiry ----

    @Test public void registeredNodeIsListedAndRoutedTo() throws Exception {
        assertEquals(404, call(phone, MAC_IP, "POST", "/v1/models/yolo/run", MAC, "jpeg").status); // unknown before registering
        registrar.setSelf(TV_URL, TV_CERT);
        assertTrue(registrar.register());
        assertTrue(registrar.status(), registrar.status().startsWith("Node of pixel (" + HUB_URL + "), registered as tv"));

        JSONObject n = json(call(phone, MAC_IP, "GET", "/v1/nodes", MAC, null)).getJSONArray("nodes").getJSONObject(0);
        assertEquals("tv", n.getString("name"));                 // from the node token, not the self-reported name
        assertEquals("Living Room TV", n.getString("label"));
        assertEquals(TV_URL, n.getString("url"));
        assertEquals(TV_CERT, n.getString("certSha256"));
        assertEquals("registered", n.getString("source"));
        assertTrue(n.getBoolean("reachable"));
        assertEquals(1000, n.getJSONObject("capacity").getInt("memoryBudgetMB"));
        assertEquals("[\"yolo\",\"pets\"]", n.getJSONArray("models").toString());
        assertEquals(1, json(call(phone, MAC_IP, "GET", "/v1/peers", MAC, null)).getJSONArray("peers").length()); // legacy alias

        JSONArray models = json(call(phone, MAC_IP, "GET", "/v1/models", MAC, null)).getJSONArray("models");
        assertEquals(3, models.length());
        assertEquals("peer:tv", models.getJSONObject(1).getString("location"));

        sent.clear();
        ApiResponse run = call(phone, MAC_IP, "POST", "/v1/models/yolo/run", MAC, "jpeg");
        assertEquals(run.body, 200, run.status);
        JSONObject o = json(run);
        assertEquals("tv", o.getString("servedBy"));
        assertEquals("pixel", o.getString("via"));
        assertEquals(List.of("tv POST /v1/models/yolo/run"), sent); // authenticated with the callback token
    }

    @Test public void silentNodeExpiresAndHeartbeatBringsItBack() throws Exception {
        registrar.setSelf(TV_URL, TV_CERT);
        assertTrue(registrar.register());
        now.addAndGet(PeerDirectory.NODE_TTL_MS - 1_000);
        assertEquals(200, call(phone, MAC_IP, "POST", "/v1/models/yolo/run", MAC, "jpeg").status);
        now.addAndGet(2_000);                                     // 91 s after the last heartbeat
        assertEquals(404, call(phone, MAC_IP, "POST", "/v1/models/yolo/run", MAC, "jpeg").status);
        assertEquals(0, json(call(phone, MAC_IP, "GET", "/v1/nodes", MAC, null)).getJSONArray("nodes").length());
        assertTrue(registrar.register());
        assertEquals(200, call(phone, MAC_IP, "POST", "/v1/models/yolo/run", MAC, "jpeg").status);
    }

    @Test public void heartbeatsKeepANodeAlive() throws Exception {
        registrar.setSelf(TV_URL, TV_CERT);
        for (int i = 0; i < 6; i++) { assertTrue(registrar.register()); now.addAndGet(NodeRegistrar.INTERVAL_MS); }
        assertEquals(200, call(phone, MAC_IP, "POST", "/v1/models/pets/run", MAC, "jpeg").status);
    }

    @Test public void nothingIsSentBeforeTheNodeListens() {
        assertFalse(registrar.register());
        assertTrue(sent.isEmpty());
        assertTrue(registrar.status().contains("not listening yet"));
    }

    @Test public void registrationIsValidated() throws Exception {
        String good = new JSONObject().put("name", "x").put("url", TV_URL).put("certSha256", TV_CERT).put("callbackToken", CALLBACK)
                .put("models", new JSONArray()).toString();
        assertEquals(200, call(phone, TV_IP, "POST", NodeRegistrar.PATH, TV_NODE, good).status);
        // The URL must point back at the registering address (a node cannot send the hub elsewhere).
        ApiResponse r = call(phone, "192.168.100.99", "POST", NodeRegistrar.PATH, TV_NODE, good);
        assertEquals(400, r.status);
        assertTrue(r.body.contains("url"));
        String noPin = new JSONObject(good).put("certSha256", "zz").toString();
        assertEquals(400, call(phone, TV_IP, "POST", NodeRegistrar.PATH, TV_NODE, noPin).status);
        String shortTok = new JSONObject(good).put("callbackToken", "short").toString();
        assertTrue(call(phone, TV_IP, "POST", NodeRegistrar.PATH, TV_NODE, shortTok).body.contains("callbackToken"));
        String badModel = new JSONObject(good).put("models", new JSONArray().put(new JSONObject().put("id", "../x"))).toString();
        assertEquals(400, call(phone, TV_IP, "POST", NodeRegistrar.PATH, TV_NODE, badModel).status);
        assertEquals(400, call(phone, TV_IP, "POST", NodeRegistrar.PATH, TV_NODE, "not json").status);
        assertEquals(405, call(phone, TV_IP, "GET", NodeRegistrar.PATH, TV_NODE, null).status);
    }

    @Test public void registeredNodeCannotTakeOverAConfiguredOne() throws Exception {
        PeerDirectory withStatic = new PeerDirectory(List.of(Peer.of("tv", TV_URL, STATIC_HUB, TV_CERT)), wire, now::get);
        assertTrue(withStatic.register(Peer.of("tv", TV_URL, CALLBACK, TV_CERT), List.of(), null).contains("configured statically"));
        assertEquals(null, withStatic.register(Peer.of("pi", "https://192.168.100.5:8443", CALLBACK, TV_CERT), List.of(), null));
        assertEquals(2, withStatic.snapshot().size());
        assertFalse(withStatic.snapshot().get(0).registered);
    }
}
