// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import android.graphics.Bitmap;

import dev.kinherd.app.api.ApiRequest;
import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.api.GatewayApi;
import dev.kinherd.app.api.GatewayApiTest;
import dev.kinherd.app.audit.AuditLog;
import dev.kinherd.app.config.GatewayConfig.Role;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.ByteArrayInputStream;
import java.util.ArrayList;
import java.util.Base64;
import java.util.Collections;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;

/** GatewayApi.handleDirect: only ticketed runs and /livez; API tokens and every other path are refused. */
public class DirectListenerTest {
    static final String API_TOKEN = "a".repeat(40);
    final AtomicLong now = new AtomicLong(1767225600_000L);
    final List<AuditLog.Entry> audit = Collections.synchronizedList(new ArrayList<>());
    final List<String> frames = new ArrayList<>();
    ModelScheduler sched;
    GatewayApi api;
    TicketVerifier tickets;
    DirectUsage usage;
    int jti;

    @Before public void setUp() throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        pk.put("clip", GatewayApiTest.pkg("clip", true));     // version "7"
        RunnerSelector sel = new RunnerSelector((p, acc) -> new ModelRunner() {
            @Override public void load() {}
            @Override public RunResult run(Bitmap b) { return RunResult.embedding(new float[]{0.6f, 0.8f}); }
            @Override public void unload() {}
            @Override public String backend() { return "fake-gpu"; }
        });
        sched = new ModelScheduler(pk, sel, new ModelScheduler.Options(2, 0, 1000), () -> 0L, b -> {}, (i, m) -> {});
        // a websocket node that (wrongly) also has an API token configured: the direct listener must still refuse it
        TokenStore tokens = TokenStore.parse(new JSONObject().put(API_TOKEN, new JSONObject().put("client", "hub").put("hub", true)), 120);
        api = new GatewayApi(new GatewayApi.Settings("pixel-7-pro", "0.3", null, 1000, 1024, 5, 120, Role.NODE), tokens,
                new RateLimiter(now::get), sched, (bytes, max) -> null, new Metrics(), audit::add, now::get, null, GatewayApi.Peering.NONE);
        tickets = new TicketVerifier(now::get, () -> "pixel-7-pro");
        tickets.setKeys(Map.of(TicketVerifierTest.KID, Base64.getDecoder().decode(TicketVerifierTest.PUB_B64)));
        usage = new DirectUsage(null, now::get);
        usage.setSender(f -> { frames.add(f); return true; });
    }

    @After public void tearDown() { sched.shutdown(); }

    String ticket(String node, String model, String ver) {
        long iat = now.get() / 1000;
        return TicketVerifierTest.sign("{\"v\":1,\"kid\":\"" + TicketVerifierTest.KID + "\",\"sub\":\"7\",\"cn\":\"photo-app\",\"node\":\"" + node
                + "\",\"model\":\"" + model + "\",\"ver\":\"" + ver + "\",\"jti\":\"" + String.format("%032x", ++jti) + "\",\"iat\":" + iat
                + ",\"exp\":" + (iat + 60) + "}");
    }

    ApiResponse call(String method, String path, String auth, byte[] body) { return call(method, path, auth, body, "192.168.100.78"); }

    ApiResponse call(String method, String path, String auth, byte[] body, String ip) {
        Map<String, String> h = new HashMap<>();
        if (auth != null) h.put("authorization", auth);
        if (body != null) h.put("content-length", String.valueOf(body.length));
        h.put("content-type", "image/jpeg");
        return api.handleDirect(new ApiRequest(method, path, h, ip, body == null ? null : new ByteArrayInputStream(body)), tickets, usage);
    }

    static String code(ApiResponse r) throws Exception { return new JSONObject(r.body).getJSONObject("error").getString("code"); }

    @Test public void sealedDirectCallIsBoundToTheTicket() throws Exception {
        dev.kinherd.app.sealing.NodeSealing sealing = new dev.kinherd.app.sealing.NodeSealing(
                dev.kinherd.app.sealing.Sealing.ed25519Signer(new byte[32]), () -> now.get() / 1000);
        api.sealing(sealing);
        api.servedName(() -> "pixel-7-pro");
        byte[] jobPub = dev.kinherd.app.sealing.Sealing.JobKey.parse(sealing.bundle()).pub;
        String tok = ticket("pixel-7-pro", "clip", "7");
        String jtiHex = String.format("%032x", jti);
        dev.kinherd.app.sealing.Sealing.Sealed req = dev.kinherd.app.sealing.Sealing.sealRequest(jobPub,
                new dev.kinherd.app.sealing.Sealing.Binding("pixel-7-pro", "clip", jtiHex), "image/jpeg", new byte[]{1, 2, 3}, now.get() / 1000);
        Map<String, String> h = new HashMap<>();
        h.put("authorization", "Ticket " + tok);
        h.put("content-length", String.valueOf(req.envelope.length));
        h.put("content-type", dev.kinherd.app.sealing.Sealing.CONTENT_TYPE);
        ApiResponse r = api.handleDirect(new ApiRequest("POST", "/v1/models/clip/run", h, "192.168.100.78", new ByteArrayInputStream(req.envelope)), tickets, usage);
        assertEquals(r.body, 200, r.status);
        JSONObject inner = req.pending.openAnswer(new JSONObject(r.body));
        assertEquals(2, inner.getJSONObject("output").getJSONArray("embedding").length());
        usage.tick(); // the use is reported with the hash of the envelope, not of the plaintext
        JSONObject item = new JSONObject(frames.get(0)).getJSONArray("items").getJSONObject(0);
        assertEquals(dev.kinherd.app.direct.Receipts.sha256Hex(req.envelope), item.getString("bodySha256"));
        // sealed for another ticket's jti: does not open
        String tok2 = ticket("pixel-7-pro", "clip", "7");
        dev.kinherd.app.sealing.Sealing.Sealed wrong = dev.kinherd.app.sealing.Sealing.sealRequest(jobPub,
                new dev.kinherd.app.sealing.Sealing.Binding("pixel-7-pro", "clip", jtiHex), "image/jpeg", new byte[]{1}, now.get() / 1000);
        h.put("authorization", "Ticket " + tok2);
        h.put("content-length", String.valueOf(wrong.envelope.length));
        r = api.handleDirect(new ApiRequest("POST", "/v1/models/clip/run", h, "192.168.100.78", new ByteArrayInputStream(wrong.envelope)), tickets, usage);
        assertEquals(400, r.status);
        assertEquals("sealed_invalid", code(r));
    }

    @Test public void ticketedRunWorksAndIsAccounted() throws Exception {
        ApiResponse r = call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "7"), new byte[]{1, 2, 3});
        assertEquals(r.body, 200, r.status);
        JSONObject o = new JSONObject(r.body);
        assertEquals("pixel-7-pro", o.getString("servedBy"));
        assertEquals(2, o.getJSONObject("output").getJSONArray("embedding").length());
        AuditLog.Entry e = audit.get(0);
        assertEquals("direct:7", e.client);
        assertEquals("DIRECT", e.method);
        assertEquals("clip", e.model);
        assertEquals(1, usage.pending());
        usage.tick();
        JSONObject item = new JSONObject(frames.get(0)).getJSONArray("items").getJSONObject(0);
        assertEquals("directUsage", new JSONObject(frames.get(0)).getString("type"));
        assertEquals("7", item.getString("sub"));
        assertEquals("clip", item.getString("model"));
        assertEquals(200, item.getInt("status"));
        assertEquals(3, item.getLong("bytes"));
        assertEquals(1767225600L, item.getLong("at"));
        assertEquals("192.168.100.78", item.getString("ip"));
        assertEquals(32, item.getString("jti").length());
    }

    @Test public void sameValidationAsOtherRuns() throws Exception {
        ApiResponse big = call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "7"), new byte[1001]);
        assertEquals(413, big.status);
        ApiResponse none = call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "7"), new byte[0]);
        assertEquals(411, none.status);
        assertEquals(2, usage.pending());                 // failed ticketed runs are reported too
    }

    @Test public void apiTokensAreNeverAccepted() throws Exception {
        for (String auth : new String[]{"Bearer " + API_TOKEN, API_TOKEN, "Ticket " + API_TOKEN, null, "Ticket "}) {
            ApiResponse r = call("POST", "/v1/models/clip/run", auth, new byte[]{1});
            assertEquals(String.valueOf(auth), 401, r.status);
            assertEquals("invalid_ticket", code(r));
        }
        assertEquals(0, usage.pending());
    }

    @Test public void ticketForAnotherNodeModelOrVersionIs401() throws Exception {
        assertEquals("invalid_ticket", code(call("POST", "/v1/models/clip/run", "Ticket " + ticket("tv", "clip", "7"), new byte[]{1})));
        assertEquals("invalid_ticket", code(call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "yolo", "7"), new byte[]{1})));
        assertEquals("invalid_ticket", code(call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "6"), new byte[]{1})));
        String t = ticket("pixel-7-pro", "clip", "7");
        assertEquals(200, call("POST", "/v1/models/clip/run", "Ticket " + t, new byte[]{1}).status);
        ApiResponse replay = call("POST", "/v1/models/clip/run", "Ticket " + t, new byte[]{1});
        assertEquals(401, replay.status);
        assertTrue(replay.body.contains("already used"));
    }

    @Test public void onlyLivezAndRunExist() throws Exception {
        assertEquals(200, call("GET", "/livez", null, null).status);
        String bearer = "Bearer " + API_TOKEN;
        for (String[] mp : new String[][]{{"GET", "/health"}, {"GET", "/metrics"}, {"GET", "/v1/models"}, {"GET", "/v1/models/clip"},
                {"GET", "/v1/models/clip/run"}, {"POST", "/v1/embed"}, {"POST", "/v1/nodes/register"}, {"POST", "/livez"},
                {"GET", "/"}, {"POST", "/v1/models/clip/run/"}, {"POST", "/v1/models/../run"}}) {
            ApiResponse r = call(mp[0], mp[1], bearer, new byte[]{1});
            assertEquals(mp[0] + " " + mp[1], 404, r.status);
            assertEquals("not_found", code(r));
        }
    }

    @Test public void lanOnlyAndUnknownModel() throws Exception {
        assertEquals(403, call("GET", "/livez", null, null, "8.8.8.8").status);
        ApiResponse r = call("POST", "/v1/models/yolo/run", "Ticket " + ticket("pixel-7-pro", "yolo", "1"), new byte[]{1});
        assertEquals(404, r.status);
        assertEquals("model_not_found", code(r));
    }

    @Test public void aFullReplayCacheIs503() throws Exception {
        tickets = new TicketVerifier(now::get, () -> "pixel-7-pro", 1);
        tickets.setKeys(Map.of(TicketVerifierTest.KID, Base64.getDecoder().decode(TicketVerifierTest.PUB_B64)));
        assertEquals(200, call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "7"), new byte[]{1}).status);
        ApiResponse r = call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "7"), new byte[]{1});
        assertEquals(503, r.status);
        assertEquals("too_many_outstanding_tickets", code(r));
        assertEquals("5", r.headers().get("Retry-After"));
    }

    @Test public void servedByIsTheHubAssignedNodeName() throws Exception {
        api.servedName(() -> "living-room-tv");
        ApiResponse r = call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "7"), new byte[]{1});
        assertEquals("living-room-tv", new JSONObject(r.body).getString("servedBy"));
        api.servedName(() -> null);                       // before the welcome: gateway.conf's name
        r = call("POST", "/v1/models/clip/run", "Ticket " + ticket("pixel-7-pro", "clip", "7"), new byte[]{1});
        assertEquals("pixel-7-pro", new JSONObject(r.body).getString("servedBy"));
    }
}
