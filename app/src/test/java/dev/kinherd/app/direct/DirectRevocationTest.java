// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import android.graphics.Bitmap;

import dev.kinherd.app.api.ApiRequest;
import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.api.GatewayApi;
import dev.kinherd.app.api.GatewayApiTest;
import dev.kinherd.app.config.GatewayConfig.Role;
import dev.kinherd.app.metrics.Metrics;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.model.Revocations;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.security.HubLease;
import dev.kinherd.app.security.RateLimiter;
import dev.kinherd.app.security.TokenStore;
import dev.kinherd.app.trust.RevocationListTest;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import java.io.ByteArrayInputStream;
import java.util.Base64;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Revocation on the node's own entry points (docs/REVOCATION.md): a direct ticket for a revoked model is refused, a
 * ticket for another owner follows the max-age rule, hub jobs for other owners too; local bearer tokens on a paired
 * node work only while the hub lease holds, and a token's own expiresAt ends it.
 */
public class DirectRevocationTest {
    static final String TOKEN = "t".repeat(40), IP = "127.0.0.1";
    static final long H = 3600_000L;
    final AtomicLong now = new AtomicLong(1767225600_000L);
    ModelScheduler sched;
    GatewayApi api;
    TicketVerifier tickets;
    DirectUsage usage;
    Revocations revs;
    int jti;

    GatewayApi api(Role role, String tokensJson) throws Exception {
        return new GatewayApi(new GatewayApi.Settings("pixel-7-pro", "0.3", null, 1000, 1024, 5, 120, role), TokenStore.parse(new JSONObject(tokensJson), 120),
                new RateLimiter(now::get), sched, (bytes, max) -> null, new Metrics(), e -> {}, now::get, null, GatewayApi.Peering.NONE);
    }

    @Before public void setUp() throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        pk.put("clip", GatewayApiTest.pkg("clip", true)); // version "7"
        RunnerSelector sel = new RunnerSelector((p, acc) -> new ModelRunner() {
            @Override public void load() {}
            @Override public RunResult run(Bitmap b) { return RunResult.embedding(new float[]{0.6f, 0.8f}); }
            @Override public void unload() {}
            @Override public String backend() { return "fake"; }
        });
        sched = new ModelScheduler(pk, sel, new ModelScheduler.Options(2, 0, 1000), () -> 0L, b -> {}, (i, m) -> {});
        api = api(Role.NODE, "{}");
        tickets = new TicketVerifier(now::get, () -> "pixel-7-pro");
        tickets.setKeys(Map.of(TicketVerifierTest.KID, Base64.getDecoder().decode(TicketVerifierTest.PUB_B64)));
        usage = new DirectUsage(null, now::get);
        revs = new Revocations(null, "h");
        gate(api);
    }

    void gate(GatewayApi a) {
        a.revocations((model, version, other) -> {
            if (revs.revoked(model, version, null)) return "model " + model + " is revoked by list serial " + revs.list().serial;
            String why = !Boolean.FALSE.equals(other) ? revs.otherOwnersRefused(TestKeys.trusted(), now.get(), 24 * H) : null;
            return why == null ? null : "jobs of other owners are refused: " + why;
        });
    }

    @After public void tearDown() { sched.shutdown(); }

    String ticket(Boolean otherOwner) {
        long iat = now.get() / 1000;
        return TicketVerifierTest.sign("{\"v\":1,\"kid\":\"" + TicketVerifierTest.KID + "\",\"sub\":\"7\",\"cn\":\"app\",\"node\":\"pixel-7-pro\",\"model\":\"clip\","
                + "\"ver\":\"7\",\"jti\":\"" + String.format("%032x", ++jti) + "\",\"iat\":" + iat + ",\"exp\":" + (iat + 60)
                + (otherOwner == null ? "" : ",\"otherOwner\":" + otherOwner) + "}");
    }

    ApiResponse direct(String tok) {
        Map<String, String> h = new HashMap<>();
        h.put("authorization", "Ticket " + tok);
        h.put("content-length", "3");
        h.put("content-type", "image/jpeg");
        return api.handleDirect(new ApiRequest("POST", "/v1/models/clip/run", h, IP, new ByteArrayInputStream(new byte[]{1, 2, 3})), tickets, usage);
    }

    static String msg(ApiResponse r) throws Exception { return new JSONObject(r.body).getJSONObject("error").getString("message"); }

    @Test public void directTicketForRevokedModelIsRefused() throws Exception {
        assertTrue(direct(ticket(false)).status != 503);
        revs.accept(RevocationListTest.list(TestKeys.SEED, 2, now.get() - H, now.get() + 24 * H, "[{\"id\":\"clip\",\"version\":\"*\"}]", ""), TestKeys.trusted(), now.get());
        ApiResponse r = direct(ticket(false));
        assertEquals(503, r.status);
        assertTrue(msg(r), msg(r).contains("revoked by list serial 2"));
        assertEquals(503, api.hubRun("hub", "clip", "image/jpeg", new byte[]{1}, null, false).status);
    }

    @Test public void otherOwnerTicketsAndJobsFollowTheMaxAge() throws Exception {
        assertTrue("no rule before lists", direct(ticket(true)).status != 503);
        revs.setHubPublishes();
        ApiResponse r = direct(ticket(true));
        assertEquals(503, r.status);
        assertTrue(msg(r), msg(r).contains("jobs of other owners are refused"));
        assertTrue("own ticket still works", direct(ticket(false)).status != 503);
        assertEquals("a ticket that does not say counts as another owner's", 503, direct(ticket(null)).status);
        assertEquals(503, api.hubRun("hub", "clip", "image/jpeg", new byte[]{1}, null, null).status);
        assertEquals(503, api.hubRun("hub", "clip", "image/jpeg", new byte[]{1}, null, true).status);
        assertTrue(api.hubRun("hub", "clip", "image/jpeg", new byte[]{1}, null, false).status != 503);
        revs.accept(RevocationListTest.list(TestKeys.SEED, 1, now.get() - H, now.get() + 24 * H, "", ""), TestKeys.trusted(), now.get());
        assertTrue(direct(ticket(true)).status != 503);
    }

    ApiResponse lan(GatewayApi a) {
        Map<String, String> h = new HashMap<>();
        h.put("authorization", "Bearer " + TOKEN);
        return a.handle(new ApiRequest("GET", "/v1/models", h, IP, null));
    }

    @Test public void localTokensNeedTheHubLeaseOnAPairedNode() throws Exception {
        GatewayApi node = api(Role.NODE, "{\"" + TOKEN + "\":{\"client\":\"hub\",\"hub\":true}}");
        assertEquals("no lease configured: as before", 200, lan(node).status);
        HubLease lease = new HubLease(null, 24 * H);
        node.lease(lease);
        assertEquals("not confirmed yet", 401, lan(node).status);
        lease.confirm(now.get());
        assertEquals(200, lan(node).status);
        now.addAndGet(23 * H);
        assertEquals(200, lan(node).status);
        lease.confirm(now.get()); // refreshed through the hub
        now.addAndGet(23 * H);
        assertEquals(200, lan(node).status);
        now.addAndGet(2 * H);
        assertEquals("expired without the hub", 401, lan(node).status);
        lease.confirm(now.get());
        lease.revoke(); // the hub refused this node's key
        ApiResponse r = lan(node);
        assertEquals(401, r.status);
        assertTrue(msg(r), msg(r).contains("revoked"));
    }

    @Test public void leaseSurvivesARestartWithinItsPairing() throws Exception {
        java.io.File f = java.io.File.createTempFile("lease", ".json");
        HubLease a = new HubLease(f, 24 * H, "hub#1");
        a.confirm(now.get());
        HubLease b = new HubLease(f, 24 * H, "hub#1");
        assertEquals(now.get() + 24 * H, b.untilMs());
        assertEquals("a new pairing starts without a lease", 0, new HubLease(f, 24 * H, "hub#2").untilMs());
        b.revoke();
        assertEquals(0, new HubLease(f, 24 * H, "hub#1").untilMs());
        HubLease c = new HubLease(null, 24 * H, "x");
        c.confirm(now.get() + 2 * H); // a confirmation in the future (the clock moved back)
        assertTrue(c.refused(now.get()).contains("future"));
        f.delete();
    }

    @Test public void httpRegisteredNodeReadsTheHubsOtherOwnerHeader() throws Exception {
        GatewayApi node = api(Role.NODE, "{\"" + TOKEN + "\":{\"client\":\"hub\",\"hub\":true}}");
        gate(node);
        revs.setHubPublishes(); // no list yet: other owners refused
        java.util.function.Function<String, Integer> run = oo -> {
            Map<String, String> h = new HashMap<>();
            h.put("authorization", "Bearer " + TOKEN);
            h.put("content-type", "image/jpeg");
            h.put("content-length", "3");
            if (oo != null) h.put("x-kinherd-other-owner", oo);
            return node.handle(new ApiRequest("POST", "/v1/models/clip/run", h, IP, new ByteArrayInputStream(new byte[]{1, 2, 3}))).status;
        };
        assertEquals(503, (int) run.apply("1"));
        assertEquals("missing header counts as another owner", 503, (int) run.apply(null));
        assertTrue(run.apply("0") != 503);
    }

    @Test public void standaloneTokensKeepWorkingUntilTheirOwnExpiry() throws Exception {
        String exp = java.time.Instant.ofEpochMilli(now.get() + H).toString();
        GatewayApi hub = api(Role.HUB, "{\"" + TOKEN + "\":{\"client\":\"ha\",\"expiresAt\":\"" + exp + "\"}}");
        Map<String, String> h = new HashMap<>();
        h.put("authorization", "Bearer " + TOKEN);
        assertTrue(hub.handle(new ApiRequest("GET", "/v1/models", h, IP, null)).status != 401);
        now.addAndGet(2 * H);
        ApiResponse r = hub.handle(new ApiRequest("GET", "/v1/models", h, IP, null));
        assertEquals(401, r.status);
        assertTrue(msg(r), msg(r).contains("expired"));
        TokenStore ts = TokenStore.parse(new JSONObject("{\"" + TOKEN + "\":{\"client\":\"ha\",\"expiresAt\":\"" + exp + "\"},\"" + "u".repeat(40) + "\":\"mac\"}"), 120);
        java.io.File ages = java.io.File.createTempFile("ages", ".json");
        ages.delete();
        java.util.List<String> lines = ts.describe(ages, now.get(), -1);
        assertEquals(2, lines.size());
        assertTrue(lines.toString(), lines.get(0).contains("0 min old, EXPIRED") && lines.get(1).contains("no expiry"));
        assertTrue(ts.describe(ages, now.get() + 3 * 86_400_000L, -1).get(1).contains("3 d old"));
        ages.delete();
    }
}
