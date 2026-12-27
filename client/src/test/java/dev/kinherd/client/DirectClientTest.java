// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.net.SocketTimeoutException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;

import javax.net.ssl.SSLHandshakeException;

/** Path selection with a direct LAN path: IPC → direct (hub route + pinned node) → relay → fallback, with fakes. */
public class DirectClientTest {
    static final String PIN_A = "aa".repeat(32), PIN_B = "bb".repeat(32);

    final AtomicLong now = new AtomicLong(1_767_225_600_000L);
    final List<String> routeBodies = new ArrayList<>();
    final List<String> calls = new ArrayList<>();
    volatile String routeAnswer;
    volatile IOException routeError;
    /** url → what the fake node does: "ok", "timeout", "pin", "busy" */
    final Map<String, String> nodes = new java.util.HashMap<>();
    DirectClient.LocalNet lan = new DirectClient.LocalNet(List.of("192.168.100.78"), List.of("192.168.100.0/24"));

    final RouterTest.Fake ipc = new RouterTest.Fake(Path.IPC, "ipc"), hub = new RouterTest.Fake(Path.RELAY, "https://ai.example.com");

    final DirectClient.Hub fakeHub = new DirectClient.Hub() {
        @Override public String label() { return "https://ai.example.com"; }
        @Override public String route(String body) throws IOException {
            routeBodies.add(body);
            if (routeError != null) throw routeError;
            return routeAnswer;
        }
    };

    final List<String> receipts = new ArrayList<>();

    final DirectClient.NodeCaller node = (url, pin, ticket, receipt, model, jpeg, connectMs, readMs) -> {
        calls.add(url + " " + pin.substring(0, 2) + " " + ticket + " " + connectMs);
        receipts.add(String.valueOf(receipt));
        String mode = nodes.getOrDefault(url, "ok");
        switch (mode) {
            case "timeout": throw new SocketTimeoutException("connect timed out");
            case "pin": throw new SSLHandshakeException("node certificate does not match the pin from the hub");
            case "busy": throw new GatewayException("busy", 429, "queue full");
            case "reset": throw new java.net.SocketException("Connection reset");
            default: return new Result(new float[]{1, 0}, null, model, "1", "npu", "tv", null, Path.DIRECT, url, 7);
        }
    };

    DirectClient direct() {
        return new DirectClient(List.of(fakeHub), node, b -> new byte[]{1, 2, 3}, () -> lan, now::get, 300, 30_000);
    }

    Router router(DirectClient d) {
        return new Router(List.of(ipc, hub), d, null, Collections.emptyMap(), now::get, 30_000, 30_000, 300_000);
    }

    static JSONObject cand(String node, String url, String pin, String ticket) throws Exception {
        return new JSONObject().put("type", "direct").put("node", node).put("url", url).put("certSha256", pin).put("ticket", ticket)
                .put("expiresAt", "2026-01-01T00:01:00Z").put("match", "subnet");
    }

    static String route(JSONObject... direct) throws Exception {
        JSONArray a = new JSONArray();
        for (JSONObject d : direct) a.put(d);
        a.put(new JSONObject().put("type", "relay").put("url", "https://ai.example.com/v1/models/clip/run"));
        return new JSONObject().put("model", new JSONObject().put("id", "clip").put("version", "1")).put("candidates", a).toString();
    }

    @Test public void directSuccess() throws Exception {
        hub.with("clip", "1", "peer:tv");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        Router r = router(direct());
        Result res = r.run("clip", null);
        assertEquals(Path.DIRECT, res.path());
        assertEquals("direct", res.path().wire());
        assertEquals("https://192.168.100.2:9443", res.gateway());
        assertEquals(List.of("https://192.168.100.2:9443 aa T1 300"), calls);
        JSONObject body = new JSONObject(routeBodies.get(0));
        assertEquals("clip", body.getString("model"));
        assertEquals("192.168.100.78", body.getJSONObject("client").getJSONArray("addrs").getString(0));
        assertEquals("192.168.100.0/24", body.getJSONObject("client").getJSONArray("subnets").getString(0));
        assertEquals(0, hub.runs.get());
        r.run("clip", null);
        assertEquals(2, routeBodies.size());               // single-use tickets: a fresh route per call
    }

    @Test public void ipcStillComesFirst() throws Exception {
        ipc.with("clip", "1", "local");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        assertEquals(Path.IPC, router(direct()).run("clip", null).path());
        assertTrue(routeBodies.isEmpty());
    }

    @Test public void directTimeoutFallsToTheNextCandidateThenTheRelay() throws Exception {
        hub.with("clip", "1", "peer:tv");
        nodes.put("https://192.168.100.2:9443", "timeout");
        nodes.put("https://10.0.0.2:9443", "timeout");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"), cand("tv", "https://10.0.0.2:9443", PIN_A, "T1"));
        Router r = router(direct());
        Result res = r.run("clip", null);
        assertEquals(Path.RELAY, res.path());
        assertEquals("relay", res.path().wire());
        assertEquals(2, calls.size());                     // both endpoints of tv (the ticket was never presented)
        assertEquals(1, hub.runs.get());
        // unreachable from this network: direct is skipped for a while instead of costing 2 × 300 ms per call
        r.run("clip", null);
        assertEquals(1, routeBodies.size());
        now.addAndGet(DirectClient.SKIP_MS);
        r.run("clip", null);
        assertEquals(2, routeBodies.size());
    }

    @Test public void pinnedCertMismatchFallsToTheRelay() throws Exception {
        hub.with("clip", "1", "peer:tv");
        nodes.put("https://192.168.100.2:9443", "pin");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_B, "T1"));
        Result res = router(direct()).run("clip", null);
        assertEquals(Path.RELAY, res.path());
        assertEquals(1, calls.size());
        assertEquals(1, hub.runs.get());
    }

    @Test public void aNodeThatAnsweredHasSpentItsTicketSoItsOtherEndpointsAreSkipped() throws Exception {
        hub.with("clip", "1", "peer:tv");
        nodes.put("https://192.168.100.2:9443", "busy");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"), cand("tv", "https://10.0.0.2:9443", PIN_A, "T1"),
                cand("phone", "https://192.168.100.5:9443", PIN_B, "T2"));
        Router r = router(direct());
        Result res = r.run("clip", null);
        assertEquals(Path.DIRECT, res.path());
        assertEquals("https://192.168.100.5:9443", res.gateway());
        assertEquals(2, calls.size());
        nodes.put("https://192.168.100.5:9443", "busy");
        assertEquals(Path.RELAY, r.run("clip", null).path());
        r.run("clip", null);
        assertEquals(3, routeBodies.size());               // a busy node is no reason to skip direct next time
    }

    @Test public void noLanAddressNoRouteCall() throws Exception {
        hub.with("clip", "1", "peer:tv");
        lan = DirectClient.LocalNet.NONE;
        assertEquals(Path.RELAY, router(direct()).run("clip", null).path());
        assertTrue(routeBodies.isEmpty());
    }

    @Test public void hubWithoutRouteIsSkippedLongerAndANetworkChangeRetries() throws Exception {
        hub.with("clip", "1", "local");
        routeError = new GatewayException("not_found", 404, "unknown endpoint /v1/route");
        Router r = router(direct());
        assertEquals(Path.RELAY, r.run("clip", null).path());
        now.addAndGet(DirectClient.SKIP_MS + 1);
        r.run("clip", null);
        assertEquals(1, routeBodies.size());
        r.invalidateAll();
        r.run("clip", null);
        assertEquals(2, routeBodies.size());
    }

    @Test public void noNearbyNodeIsRemembered() throws Exception {
        hub.with("clip", "1", "peer:tv");
        routeAnswer = route();
        Router r = router(direct());
        assertEquals(Path.RELAY, r.run("clip", null).path());
        r.run("clip", null);
        assertEquals(1, routeBodies.size());
    }

    String unavailable(String why) throws Exception { return new JSONObject(route()).put("directUnavailable", why).toString(); }

    /** Route calls after {@code ms} past a first relayed run with no direct node because of {@code why}. */
    int routesAfter(String why, long ms) throws Exception {
        routeBodies.clear();
        routeAnswer = why == null ? route() : unavailable(why);
        Router r = router(direct());
        assertEquals(Path.RELAY, r.run("clip", null).path());
        now.addAndGet(ms);
        r.run("clip", null);
        return routeBodies.size();
    }

    @Test public void directUnavailableChoosesTheSkip() throws Exception {
        hub.with("clip", "1", "peer:tv");
        assertEquals(60_000, DirectClient.skipMs(null));
        assertEquals(60_000, DirectClient.skipMs("no_node_near"));
        assertEquals(5_000, DirectClient.skipMs("quota_reserved"));
        assertEquals(30_000, DirectClient.skipMs("insufficient_credits"));
        assertEquals(600_000, DirectClient.skipMs("disabled"));
        assertEquals(60_000, DirectClient.skipMs("something_new"));
        assertEquals(1, routesAfter("quota_reserved", 4_000));
        assertEquals(2, routesAfter("quota_reserved", 5_001));
        assertTrue(DirectClient.backsOff(null));              // absent: as no_node_near
        assertTrue(DirectClient.backsOff("no_node_near"));
        assertFalse(DirectClient.backsOff("quota_reserved"));
        assertFalse(DirectClient.backsOff("something_new"));
        assertEquals(1, routesAfter(null, 4_999));           // a first miss: 5 s (MISS_BACKOFF_MS)
        assertEquals(2, routesAfter(null, 5_001));
        assertEquals(1, routesAfter("no_node_near", 4_999));
        assertEquals(2, routesAfter("no_node_near", 5_001));
        assertEquals(1, routesAfter("something_new", 59_000));
        assertEquals(2, routesAfter("something_new", 60_001));
        assertEquals(2, routesAfter("insufficient_credits", 30_001));
        assertEquals(1, routesAfter("disabled", 9 * 60_000));
        assertEquals(2, routesAfter("disabled", 10 * 60_000 + 1));
        assertEquals("disabled", DirectClient.parseRoute(unavailable("disabled"), 0).directUnavailable);
        assertEquals(null, DirectClient.parseRoute(route(), 0).directUnavailable);
    }

    /** Runs {@code d} once for clip; returns the attempts (null result means no direct answer). */
    List<String> attempt(DirectClient d, boolean expectDirect) throws Exception {
        List<String> attempts = new ArrayList<>();
        Result res = d.run("clip", null, null, attempts, new PaymentRequiredException[1]);
        assertEquals(attempts.toString(), expectDirect, res != null);
        return attempts;
    }

    @Test public void noNodeNearBacksOffAndADirectAnswerResetsIt() throws Exception {
        assertEquals(List.of(5_000L, 15_000L, 60_000L), List.of(DirectClient.missSkipMs(1), DirectClient.missSkipMs(2), DirectClient.missSkipMs(3)));
        assertEquals(60_000, DirectClient.missSkipMs(50));
        now.set(java.time.Instant.parse("2025-12-31T23:57:00Z").toEpochMilli()); // the ladder below ends before the tickets expire
        DirectClient d = direct();
        routeAnswer = unavailable("no_node_near");
        long[] skips = {5_000, 15_000, 60_000, 60_000};
        for (int i = 0; i < skips.length; i++) {
            attempt(d, false);
            assertEquals(i + 1, routeBodies.size());
            now.addAndGet(skips[i] - 1);
            assertTrue(attempt(d, false).get(0).startsWith("direct: skipped for "));
            assertEquals(i + 1, routeBodies.size());
            now.addAndGet(1);
        }
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        attempt(d, true);
        routeAnswer = unavailable("no_node_near");        // after a direct answer the ladder starts again at 5 s
        attempt(d, false);
        now.addAndGet(5_000);
        attempt(d, false);
        assertEquals(7, routeBodies.size());
    }

    @Test public void aResetOnTheCachedTicketThenOneEmptyRouteCostsSecondsNotAMinute() throws Exception {
        // the demo: the cached ticket hits "Connection reset" (the node's listener restarted), the next route answer
        // catches the node between two advertisements, and moments later the hub offers it again
        now.set(java.time.Instant.parse("2026-01-01T00:00:00Z").toEpochMilli());
        DirectClient d = direct();
        routeAnswer = multi(100, cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        attempt(d, true);
        attempt(d, true);
        assertEquals(1, routeBodies.size());
        nodes.put("https://192.168.100.2:9443", "reset");
        routeAnswer = unavailable("no_node_near");
        List<String> a = attempt(d, false);
        assertTrue(a.toString(), a.get(0).contains("(cached ticket): Connection reset"));
        assertEquals(2, routeBodies.size());
        nodes.remove("https://192.168.100.2:9443");
        routeAnswer = multi(100, cand("tv", "https://192.168.100.2:9443", PIN_A, "T2"));
        now.addAndGet(3_000);
        assertTrue(attempt(d, false).get(0).startsWith("direct: skipped for 2 s"));
        now.addAndGet(2_000);
        attempt(d, true);
        assertEquals(3, routeBodies.size());
        assertTrue(calls.get(calls.size() - 1).contains(" T2 "));
    }

    @Test public void unreachableNodesShareTheBackoff() throws Exception {
        DirectClient d = direct();
        nodes.put("https://192.168.100.2:9443", "timeout");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        attempt(d, false);
        now.addAndGet(5_000);
        attempt(d, false);                                  // second miss: 15 s
        now.addAndGet(14_999);
        attempt(d, false);
        assertEquals(2, routeBodies.size());
        now.addAndGet(1);
        nodes.remove("https://192.168.100.2:9443");
        attempt(d, true);
        assertEquals(3, routeBodies.size());
    }

    @Test public void otherReasonsDoNotAdvanceTheBackoff() throws Exception {
        DirectClient d = direct();
        routeAnswer = unavailable("quota_reserved");
        attempt(d, false);
        now.addAndGet(5_000);
        attempt(d, false);
        now.addAndGet(5_000);
        routeAnswer = unavailable("no_node_near");
        attempt(d, false);                                  // the first no_node_near: still 5 s
        now.addAndGet(5_000);
        attempt(d, false);
        assertEquals(4, routeBodies.size());
    }

    @Test public void invalidateRestartsTheBackoff() throws Exception {
        DirectClient d = direct();
        routeAnswer = unavailable("no_node_near");
        attempt(d, false);
        now.addAndGet(5_000);
        attempt(d, false);                                  // 2nd miss: 15 s
        d.invalidate();
        attempt(d, false);                                  // network change: at once, and a 1st miss again
        now.addAndGet(5_000);
        attempt(d, false);
        assertEquals(4, routeBodies.size());
    }

    @Test public void insufficientCreditsForDirectSurfacesAsPaymentRequired() throws Exception {
        routeAnswer = unavailable("insufficient_credits");    // the relay has no such model either: nothing serves it
        try {
            router(direct()).run("clip", null);
            fail("expected PaymentRequiredException");
        } catch (PaymentRequiredException e) {
            assertTrue(e.insufficientCredits());
        }
        hub.with("clip", "1", "peer:tv");                      // another path that serves it still wins
        routeBodies.clear();
        assertEquals(Path.RELAY, router(direct()).run("clip", null).path());
    }

    String multi(int uses, JSONObject... c) throws Exception {
        return new JSONObject(route(c)).put("reusable", true).put("uses", uses).toString();
    }

    @Test public void multiUseTicketsAreReusedUpToNUses() throws Exception {
        hub.with("clip", "1", "peer:tv");
        now.set(java.time.Instant.parse("2026-01-01T00:00:00Z").toEpochMilli());
        routeAnswer = multi(3, cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        Router r = router(direct());
        Result first = r.run("clip", null);
        assertEquals(Path.DIRECT, first.path());
        assertTrue(first.routeMs() >= 0);
        Result second = r.run("clip", null);
        assertEquals(0, second.routeMs());                 // cached ticket: no route call
        r.run("clip", null);
        assertEquals(1, routeBodies.size());               // 3 uses from one route
        routeAnswer = multi(3, cand("tv", "https://192.168.100.2:9443", PIN_A, "T2"));
        r.run("clip", null);
        assertEquals(2, routeBodies.size());               // used up: a new route
        assertTrue(calls.get(3).contains(" T2 "));
    }

    @Test public void cachedTicketsExpireBeforeTheirTicket() throws Exception {
        hub.with("clip", "1", "peer:tv");
        now.set(java.time.Instant.parse("2026-01-01T00:00:00Z").toEpochMilli());
        routeAnswer = multi(100, cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        Router r = router(direct());
        r.run("clip", null);
        now.addAndGet(60_000 - DirectClient.REUSE_MARGIN_MS - 1);
        r.run("clip", null);
        assertEquals(1, routeBodies.size());
        now.addAndGet(1);
        r.run("clip", null);
        assertEquals(2, routeBodies.size());
    }

    @Test public void aFailureDropsTheCachedTicket() throws Exception {
        hub.with("clip", "1", "peer:tv");
        now.set(java.time.Instant.parse("2026-01-01T00:00:00Z").toEpochMilli());
        routeAnswer = multi(10, cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        Router r = router(direct());
        r.run("clip", null);
        nodes.put("https://192.168.100.2:9443", "busy");
        routeAnswer = multi(10, cand("phone", "https://192.168.100.5:9443", PIN_B, "T2"));
        Result res = r.run("clip", null);                  // cached T1 fails → dropped → fresh route → phone
        assertEquals("https://192.168.100.5:9443", res.gateway());
        assertEquals(2, routeBodies.size());
        r.run("clip", null);
        assertEquals(2, routeBodies.size());               // now T2 is cached
        assertTrue(calls.get(calls.size() - 1).contains(" T2 "));
    }

    @Test public void singleUseTicketsAreNeverCached() throws Exception {
        hub.with("clip", "1", "peer:tv");
        now.set(java.time.Instant.parse("2026-01-01T00:00:00Z").toEpochMilli());
        routeAnswer = new JSONObject(route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"))).put("reusable", true).toString();
        Router r = router(direct());
        r.run("clip", null);
        r.run("clip", null);
        assertEquals(2, routeBodies.size());
    }

    @Test public void routeParsingDropsMalformedCandidates() throws Exception {
        String a = route(cand("tv", "https://192.168.100.2:9443", "not-a-pin", "T"), cand("tv", "", PIN_A, "T"),
                cand("tv", "https://192.168.100.2:9443", PIN_A.toUpperCase().replaceAll("(..)", "$1:").substring(0, 95), "T"));
        DirectClient d = direct();
        routeAnswer = a;
        hub.with("clip", "1", "peer:tv");
        assertEquals(Path.DIRECT, router(d).run("clip", null).path());
        assertEquals(1, calls.size());                     // only the third (colon / upper-case pin normalised)
        assertTrue(calls.get(0).contains(" aa "));
    }

    @Test public void urlsAndPins() throws Exception {
        assertEquals("https://192.168.100.2:9443", DirectHttps.baseUrl("https://192.168.100.2:9443/"));
        for (String bad : new String[]{"http://192.168.100.2:9443", "https://u:p@192.168.100.2:9443", "https://192.168.100.2:9443/x", "https://x?y"})
            try { DirectHttps.baseUrl(bad); org.junit.Assert.fail(bad); } catch (GatewayException expected) {}
        assertNull(DirectHttps.normalizePin("abc"));
        assertEquals(PIN_A, DirectHttps.normalizePin(PIN_A.toUpperCase()));
        assertEquals("192.168.100.0/24", GatewayClient.subnet(new byte[]{(byte) 192, (byte) 168, 100, 78}, 24));
        assertEquals("10.1.0.0/16", GatewayClient.subnet(new byte[]{10, 1, 2, 3}, 16));
        assertFalse(DirectClient.routeBody("clip", null, lan).contains("version"));
        assertTrue(DirectClient.routeBody("clip", "1", lan).contains("\"version\":\"1\""));
    }

    // ---- marketplace: priced tickets, receipts, preferences ----

    static final String RSEED_B64 = java.util.Base64.getEncoder().encodeToString(
            ReceiptSigningTest.hex("202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"));

    static String ticketWithJti(String jti) {
        return java.util.Base64.getUrlEncoder().withoutPadding().encodeToString(
                ("{\"v\":1,\"jti\":\"" + jti + "\",\"rpk\":\"Kay64UG8yvCyLhqU000LxzYeUm0L/hLIl5S8kyKWbdc=\"}").getBytes()) + ".c2ln";
    }

    static JSONObject priced(String node, String url, String jti, double credits) throws Exception {
        return cand(node, url, PIN_A, ticketWithJti(jti)).put("receiptKey", RSEED_B64)
                .put("price", new JSONObject().put("credits", credits).put("listing", 4));
    }

    @Test public void pricedTicketsSignEveryUseInOrder() throws Exception {
        hub.with("clip", "1", "peer:tv");
        now.set(java.time.Instant.parse("2026-01-01T00:00:00Z").toEpochMilli());
        String jti = "0123456789abcdef0123456789abcdef";
        routeAnswer = multi(5, priced("tv", "https://192.168.100.2:9443", jti, 0.01455));
        Router r = router(direct());
        Result first = r.run("clip", null);
        assertEquals(Path.DIRECT, first.path());
        assertEquals(0.01455, first.price(), 1e-9);
        r.run("clip", null);
        UseReceipts.Signer s = new UseReceipts.Signer(ReceiptSigningTest.hex("202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"), jti);
        byte[] body = {1, 2, 3};
        assertEquals(List.of(s.receipt(1, body), s.receipt(2, body)), receipts);
        assertEquals(1, routeBodies.size());
        assertFalse(receipts.get(0).contains(RSEED_B64));
    }

    @Test public void aFailedPricedTicketIsDroppedAndTheNextRouteStartsAtSeqOne() throws Exception {
        hub.with("clip", "1", "peer:tv");
        now.set(java.time.Instant.parse("2026-01-01T00:00:00Z").toEpochMilli());
        routeAnswer = multi(5, priced("tv", "https://192.168.100.2:9443", "aa".repeat(16), 0.01));
        Router r = router(direct());
        r.run("clip", null);
        nodes.put("https://192.168.100.2:9443", "busy");
        routeAnswer = multi(5, priced("phone", "https://192.168.100.5:9443", "bb".repeat(16), 0.02));
        Result res = r.run("clip", null);
        assertEquals("https://192.168.100.5:9443", res.gateway());
        assertTrue(receipts.get(1).startsWith("2."));      // the cached ticket's 2nd use (refused by the node)
        assertTrue(receipts.get(2).startsWith("1."));      // a new ticket starts again at 1
    }

    @Test public void freeTicketsSendNoReceiptAndPricedOnesWithoutAJtiAreSkipped() throws Exception {
        hub.with("clip", "1", "peer:tv");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        router(direct()).run("clip", null);
        assertEquals("null", receipts.get(0));
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1").put("receiptKey", RSEED_B64));
        assertEquals(Path.RELAY, router(direct()).run("clip", null).path()); // cannot sign without the ticket's jti
    }

    @Test public void routeCarriesTheMarketPreferences() throws Exception {
        String b = DirectClient.body("clip", "1", lan, new DirectClient.Market("cheapest", 0.02));
        JSONObject o = new JSONObject(b);
        assertEquals("cheapest", o.getString("preference"));
        assertEquals(0.02, o.getDouble("maxPrice"), 1e-12);
        assertFalse(new JSONObject(DirectClient.routeBody("clip", null, lan)).has("preference"));
    }

    @Test public void reasonsNameTheChosenPath() throws Exception {
        hub.with("clip", "1", "peer:tv");
        routeAnswer = route(cand("tv", "https://192.168.100.2:9443", PIN_A, "T1"));
        Router r = router(direct());
        assertEquals("direct: first try", r.run("clip", null).reason());
        assertTrue(r.run("clip", null).reason(), r.run("clip", null).reason().startsWith("direct: "));
        ipc.with("clip", "1", "local");
        r.invalidateAll();                                 // (the IPC model list is cached)
        assertEquals("ipc: same device", r.run("clip", null).reason());
    }
}
