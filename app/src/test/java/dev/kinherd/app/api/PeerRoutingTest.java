// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.api;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import android.graphics.Bitmap;

import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.metrics.PrometheusFormat;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.peer.DiscoveredGateways;
import dev.kinherd.app.peer.Peer;
import dev.kinherd.app.peer.PeerDirectory;
import dev.kinherd.app.peer.PeerTransport;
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
import java.io.IOException;
import java.net.SocketTimeoutException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;

/** Two real gateways ("phone" and "tv") that list each other as peers, joined by an in-memory transport. */
public class PeerRoutingTest {
    static final String MAC = "m".repeat(40), HA = "h".repeat(40);
    static final String PHONE_TO_TV = "p".repeat(40), TV_TO_PHONE = "t".repeat(40);
    static final String TV_CERT = "a".repeat(64), PHONE_CERT = "b".repeat(64);

    /** Routes a peer request to the target gateway's GatewayApi, like HTTPS would; scriptable failures. */
    final class Wire implements PeerTransport {
        final Map<String, GatewayApi> apis = new HashMap<>();
        final List<String> sent = Collections.synchronizedList(new ArrayList<>());
        volatile IOException fail;
        volatile Response canned;

        @Override public Response send(Peer p, String method, String path, Map<String, String> headers, byte[] body, int timeoutMs) throws IOException {
            sent.add(p.name + " " + method + " " + path + " hop=" + headers.get(PeerDirectory.HOP_HEADER));
            if (fail != null) throw fail;
            if (canned != null && "POST".equals(method)) return canned;
            Map<String, String> h = new HashMap<>();
            for (Map.Entry<String, String> e : headers.entrySet()) h.put(e.getKey().toLowerCase(Locale.ROOT), e.getValue());
            h.put("authorization", "Bearer " + p.token);
            if (body != null) h.put("content-length", String.valueOf(body.length));
            ApiResponse r = apis.get(p.name).handle(new ApiRequest(method, path, h, "192.168.100.78", new ByteArrayInputStream(body == null ? new byte[0] : body)));
            return new Response(r.status, r.body, r.headers().get("Retry-After"));
        }
    }

    private final AtomicLong now = new AtomicLong(1_000_000);
    private final Wire wire = new Wire();
    private final List<AuditLog.Entry> phoneAudit = Collections.synchronizedList(new ArrayList<>()),
            tvAudit = Collections.synchronizedList(new ArrayList<>());
    private final Metrics phoneMetrics = new Metrics();
    private final List<ModelScheduler> scheds = new ArrayList<>();
    private PeerDirectory phonePeers, tvPeers;
    private GatewayApi phone, tv;
    private final DiscoveredGateways discovered = new DiscoveredGateways(Collections.emptyList());

    private ModelScheduler sched(String... ids) throws Exception {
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
        Peer tvPeer = Peer.of("tv", "https://192.168.100.2:8443", PHONE_TO_TV, TV_CERT);
        Peer phonePeer = Peer.of("phone", "https://192.168.100.78:8443", TV_TO_PHONE, PHONE_CERT);
        phonePeers = new PeerDirectory(List.of(tvPeer), wire, now::get);
        tvPeers = new PeerDirectory(List.of(phonePeer), wire, now::get);
        JSONObject phoneToks = new JSONObject().put(MAC, "mac").put(TV_TO_PHONE, "tv-gw")
                .put(HA, new JSONObject().put("client", "ha").put("models", new JSONArray().put("pets")));
        JSONObject tvToks = new JSONObject().put(PHONE_TO_TV, "phone-gw");
        ImageDecoder dec = (b, m) -> null;
        ImageEncoder enc = b -> "jpeg-of-pixels".getBytes(StandardCharsets.UTF_8);
        phone = new GatewayApi(new GatewayApi.Settings("phone", "0.3", null, 1000, 1024, 5), TokenStore.parse(phoneToks, 120),
                new RateLimiter(now::get), sched("clip"), dec, phoneMetrics, phoneAudit::add, now::get, null,
                new GatewayApi.Peering(phonePeers, wire, enc, discovered::json));
        tv = new GatewayApi(new GatewayApi.Settings("tv", "0.3", null, 1000, 1024, 5), TokenStore.parse(tvToks, 120),
                new RateLimiter(now::get), sched("yolo", "pets"), dec, new Metrics(), tvAudit::add, now::get, null,
                new GatewayApi.Peering(tvPeers, wire, enc, null));
        wire.apis.put("tv", tv);
        wire.apis.put("phone", phone);
        phonePeers.pollAll();
        tvPeers.pollAll();
        wire.sent.clear();
    }

    @After public void tearDown() { for (ModelScheduler s : scheds) s.shutdown(); }

    private ApiResponse call(GatewayApi api, String method, String path, String token, String body, Map<String, String> extra) {
        Map<String, String> h = new HashMap<>();
        if (token != null) h.put("authorization", "Bearer " + token);
        byte[] b = body == null ? new byte[0] : body.getBytes(StandardCharsets.UTF_8);
        if (body != null) { h.put("content-length", String.valueOf(b.length)); h.put("content-type", "image/jpeg"); }
        if (extra != null) h.putAll(extra);
        return api.handle(new ApiRequest(method, path, h, "192.168.100.10", new ByteArrayInputStream(b)));
    }

    private ApiResponse call(GatewayApi api, String method, String path, String token, String body) { return call(api, method, path, token, body, null); }

    private static JSONObject json(ApiResponse r) throws Exception { return new JSONObject(r.body); }

    private static String code(ApiResponse r) throws Exception { return json(r).getJSONObject("error").getString("code"); }

    @Test public void forwardsModelOnlyThePeerHas() throws Exception {
        ApiResponse r = call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg");
        assertEquals(r.body, 200, r.status);
        JSONObject o = json(r);
        assertEquals("tv", o.getString("servedBy"));
        assertEquals("phone", o.getString("via"));
        assertEquals("yolo", o.getJSONObject("model").getString("id"));
        assertEquals("fake-npu", o.getString("backend"));
        assertEquals(List.of("tv POST /v1/models/yolo/run hop=1"), wire.sent);
        AuditLog.Entry a = phoneAudit.get(phoneAudit.size() - 1);
        assertEquals("mac", a.client);
        assertEquals("tv", a.peer);
        assertEquals(200, a.status);
        assertTrue(AuditLog.toJson(a, java.time.Instant.EPOCH).contains("\"peer\":\"tv\""));
        AuditLog.Entry t = tvAudit.get(tvAudit.size() - 1);
        assertEquals("phone-gw", t.client);   // the hop uses the peer token
        assertNull(t.peer);
        String prom = PrometheusFormat.render(phoneMetrics.snapshot(), List.of(), 0, 1);
        assertTrue(prom, prom.contains("aigateway_forwarded_requests_total{peer=\"tv\",model=\"yolo\",status=\"200\"} 1"));
        assertTrue(prom.contains("aigateway_requests_total{model=\"yolo\",status=\"200\"} 1"));
    }

    @Test public void localModelsWinAndAreNotForwarded() throws Exception {
        JSONObject o = json(call(phone, "POST", "/v1/models/clip/run", MAC, "jpeg"));
        assertEquals("phone", o.getString("servedBy"));
        assertFalse(o.has("via"));
        assertTrue(wire.sent.isEmpty());
    }

    @Test public void modelListShowsLocationAndNoReExport() throws Exception {
        JSONArray m = json(call(phone, "GET", "/v1/models", MAC, null)).getJSONArray("models");
        Map<String, String> loc = new LinkedHashMap<>();
        for (int i = 0; i < m.length(); i++) loc.put(m.getJSONObject(i).getString("id"), m.getJSONObject(i).getString("location"));
        assertEquals(Map.of("clip", "local", "yolo", "peer:tv", "pets", "peer:tv"), loc);
        // The TV polled the phone with hop 1, so it only learned the phone's own model, not the phone's view of the TV.
        assertEquals(List.of("clip"), new ArrayList<>(tvPeers.remoteModels().keySet()));
        JSONArray polled = json(call(tv, "GET", "/v1/models", PHONE_TO_TV, null, Map.of("x-gateway-hop", "1"))).getJSONArray("models");
        assertEquals(2, polled.length());
        for (int i = 0; i < polled.length(); i++) assertEquals("local", polled.getJSONObject(i).getString("location"));
        assertEquals("peer:tv", json(call(phone, "GET", "/v1/models/yolo", MAC, null)).getString("location"));
        assertEquals(3, json(phone.localModels("com.app")).getJSONArray("models").length()); // IPC sees remote models too
    }

    @Test public void scopesApplyToTheRequestingClient() throws Exception {
        JSONArray m = json(call(phone, "GET", "/v1/models", HA, null)).getJSONArray("models");
        assertEquals(1, m.length());
        assertEquals("pets", m.getJSONObject(0).getString("id"));
        ApiResponse r = call(phone, "POST", "/v1/models/yolo/run", HA, "jpeg");
        assertEquals(404, r.status);
        assertEquals("model_not_found", code(r));
        assertTrue(wire.sent.isEmpty());
        assertEquals(200, call(phone, "POST", "/v1/models/pets/run", HA, "jpeg").status);
    }

    @Test public void hopsAreLimitedToOne() throws Exception {
        ApiResponse loop = call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg", Map.of("x-gateway-hop", "2"));
        assertEquals(508, loop.status);
        assertEquals("loop_detected", code(loop));
        // An already-forwarded request is served locally but never forwarded again.
        ApiResponse once = call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg", Map.of("x-gateway-hop", "1"));
        assertEquals(404, once.status);
        assertEquals(200, call(phone, "POST", "/v1/models/clip/run", MAC, "jpeg", Map.of("x-gateway-hop", "1")).status);
        assertEquals(400, call(phone, "GET", "/v1/models", MAC, null, Map.of("x-gateway-hop", "-1")).status);
        assertEquals(400, call(phone, "GET", "/v1/models", MAC, null, Map.of("x-gateway-hop", "x")).status);
        assertTrue(wire.sent.isEmpty());
    }

    @Test public void mutualPeersNeverLoopOnUnknownModels() throws Exception {
        now.addAndGet(PeerDirectory.ON_DEMAND_MIN_MS + 1);
        ApiResponse r = call(phone, "POST", "/v1/models/nowhere/run", MAC, "jpeg");
        assertEquals(404, r.status);
        for (String s : wire.sent) assertTrue(s, s.contains("GET /v1/models hop=1")); // only an on-demand poll, no forward
    }

    @Test public void onDemandPollFindsNewPeerModels() throws Exception {
        tvPeers.pollAll();
        scheds.get(1).shutdown();
        GatewayApi tv2 = new GatewayApi(new GatewayApi.Settings("tv", "0.3", null, 1000, 1024, 5),
                TokenStore.parse(new JSONObject().put(PHONE_TO_TV, "phone-gw"), 120), new RateLimiter(now::get), sched("yolo", "pets", "ocr"),
                (b, m) -> null, new Metrics(), tvAudit::add, now::get, null);
        wire.apis.put("tv", tv2);
        assertEquals(404, call(phone, "POST", "/v1/models/ocr/run", MAC, "jpeg").status); // polled < 10 s ago: no on-demand poll
        now.addAndGet(PeerDirectory.ON_DEMAND_MIN_MS + 1);
        ApiResponse r = call(phone, "POST", "/v1/models/ocr/run", MAC, "jpeg");
        assertEquals(r.body, 200, r.status);
        assertEquals("tv", json(r).getString("servedBy"));
    }

    @Test public void unreachablePeerAnswers502AndIsDropped() throws Exception {
        wire.fail = new IOException("connect failed: EHOSTUNREACH");
        ApiResponse r = call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg");
        assertEquals(502, r.status);
        assertEquals("peer_unavailable", code(r));
        assertEquals("tv", phoneAudit.get(phoneAudit.size() - 1).peer);
        assertEquals(1, json(call(phone, "GET", "/v1/models", MAC, null)).getJSONArray("models").length());
        JSONObject peers = json(call(phone, "GET", "/v1/peers", MAC, null)).getJSONArray("peers").getJSONObject(0);
        assertFalse(peers.getBoolean("reachable"));
        assertTrue(peers.getString("error").contains("EHOSTUNREACH"));
        wire.fail = null;
        assertTrue(json(call(phone, "POST", "/v1/peers/refresh", MAC, "")).getJSONArray("peers").getJSONObject(0).getBoolean("reachable"));
        assertEquals(200, call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg").status);
    }

    @Test public void peerTimeoutAnswers504() throws Exception {
        wire.fail = new SocketTimeoutException("read timed out");
        ApiResponse r = call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg");
        assertEquals(504, r.status);
        assertEquals("timeout", code(r));
    }

    @Test public void peerErrorsPassThroughExceptCredentialErrors() throws Exception {
        wire.canned = new PeerTransport.Response(429, ApiError.BUSY.json("queue full"), "1");
        ApiResponse busy = call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg");
        assertEquals(429, busy.status);
        assertEquals("busy", code(busy));
        assertEquals("1", busy.headers().get("Retry-After"));
        wire.canned = new PeerTransport.Response(401, ApiError.UNAUTHORIZED.json("bad token"), null);
        ApiResponse auth = call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg");
        assertEquals(502, auth.status); // the client's own token was fine
        assertEquals("peer_unavailable", code(auth));
        wire.canned = new PeerTransport.Response(404, ApiError.MODEL_NOT_FOUND.json("gone"), null);
        assertEquals(404, call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg").status);
        assertEquals("model_not_found", code(call(phone, "POST", "/v1/models/yolo/run", MAC, "jpeg"))); // forgotten: not sent again
        assertEquals(3, wire.sent.size());
    }

    @Test public void sameDeviceCallsAreForwardedAsJpeg() throws Exception {
        ApiResponse r = phone.localRun("com.example.app", "yolo", 10, 10, 400, () -> null);
        assertEquals(r.body, 200, r.status);
        assertEquals("tv", json(r).getString("servedBy"));
        assertEquals("phone", json(r).getString("via"));
        AuditLog.Entry a = phoneAudit.get(phoneAudit.size() - 1);
        assertEquals("com.example.app", a.client);
        assertEquals("tv", a.peer);
    }

    @Test public void peersEndpointListsDiscoveredButUntrustedGateways() throws Exception {
        discovered.found("mac-gw", "192.168.100.9", 8443, "mac", "0.3", "c".repeat(64));
        JSONObject o = json(call(phone, "GET", "/v1/peers", MAC, null));
        JSONObject p = o.getJSONArray("peers").getJSONObject(0);
        assertEquals("tv", p.getString("name"));
        assertTrue(p.getBoolean("reachable"));
        assertEquals(2, p.getJSONArray("models").length());
        assertFalse(o.toString().contains(PHONE_TO_TV)); // never the peer token
        JSONObject d = o.getJSONArray("discovered").getJSONObject(0);
        assertEquals("mac", d.getString("name"));
        assertFalse(d.getBoolean("configured"));
        assertEquals(404, call(phone, "POST", "/v1/models/anything/run", MAC, "x").status); // discovered ≠ routable
    }
}
