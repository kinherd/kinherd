// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.graphics.Bitmap;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.net.SocketTimeoutException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

/**
 * One logical request: the same X-Request-ID on every attempt, nothing sent elsewhere once a request may have run
 * (read timeout after the body was sent, 409 duplicate_request), the relay waiting past the hub's own limit, and the
 * call deadline.
 */
public class OutcomeUnknownTest {
    final AtomicLong now = new AtomicLong(1_000);

    /** A relay fake that records the request ids it got and fails with {@code error} (null: serves the run). */
    static class Hub extends RouterTest.Fake {
        final List<String> ids = Collections.synchronizedList(new ArrayList<>());
        volatile IOException error;
        volatile long maxAttemptMs;

        Hub(String label) { super(Path.RELAY, label); with("clip", "1", "local"); }

        @Override public Result run(String id, Bitmap b, String requestId) throws IOException {
            ids.add(requestId);
            if (error != null) { runs.incrementAndGet(); throw error; }
            return run(id, b);
        }

        @Override public long maxAttemptMs() { return maxAttemptMs; }
    }

    static OutcomeUnknownException readTimeout(String where) {
        return new OutcomeUnknownException(where, new SocketTimeoutException("Read timed out"));
    }

    static final Fallback LOCAL = (id, b) -> new Result(new float[]{0, 1}, null, id, "1", "app-cpu", "app", null, Path.FALLBACK, "fallback", 1);

    Router router(List<Transport> ts, Router.DirectPath direct, Fallback fb, long deadlineMs) {
        return new Router(ts, direct, fb, Collections.emptyMap(), now::get, 30_000, 30_000, 300_000, deadlineMs);
    }

    @Test public void everyAttemptOfOneCallCarriesTheSameRequestId() throws Exception {
        Hub a = new Hub("https://hub-a.example"), b = new Hub("https://hub-b.example");
        a.error = new GatewayException("busy", 429, "queue full");          // an error answer: not run, b may serve it
        Router r = router(List.of(a, b), null, null, Router.DEFAULT_CALL_DEADLINE_MS);
        Result res = r.run("clip", null, "req-00000001");
        assertEquals("https://hub-b.example", res.gateway());
        assertEquals(List.of("req-00000001"), a.ids);
        assertEquals(List.of("req-00000001"), b.ids);
        a.ids.clear(); b.ids.clear();
        r.invalidateAll();
        r.run("clip", null);                                                // a new call: a new id, shared again
        assertEquals(1, a.ids.size());
        assertEquals(a.ids, b.ids);
        assertTrue(HttpsTransport.REQUEST_ID.matcher(a.ids.get(0)).matches());
    }

    @Test public void aRelayReadTimeoutIsNotSentToAnotherHub() throws Exception {
        Hub a = new Hub("https://hub-a.example"), b = new Hub("https://hub-b.example");
        a.error = readTimeout("https://hub-a.example");
        try {
            router(List.of(a, b), null, null, Router.DEFAULT_CALL_DEADLINE_MS).run("clip", null);
            fail();
        } catch (GatewayUnavailableException e) {
            assertTrue(e.getCause() instanceof OutcomeUnknownException);
            assertTrue(String.join("; ", e.attempts), String.join("; ", e.attempts).contains("outcome on https://hub-a.example is unknown"));
        }
        assertEquals(1, a.runs.get());
        assertEquals(0, b.runs.get());
        assertTrue(b.ids.isEmpty());
    }

    @Test public void anUnknownOutcomeStillUsesTheLocalFallback() throws Exception {
        Hub a = new Hub("https://hub-a.example"), b = new Hub("https://hub-b.example");
        a.error = readTimeout("https://hub-a.example");
        Result res = router(List.of(a, b), null, LOCAL, Router.DEFAULT_CALL_DEADLINE_MS).run("clip", null);
        assertEquals(Path.FALLBACK, res.path());
        assertEquals(0, b.runs.get());
    }

    @Test public void anUnknownOutcomeStaysTheCauseWhenTheFallbackFails() throws Exception {
        Hub a = new Hub("https://hub-a.example"), b = new Hub("https://hub-b.example");
        a.error = new GatewayException("busy", 429, "queue full");
        b.error = readTimeout("https://hub-b.example");
        IllegalStateException broken = new IllegalStateException("no local model");
        for (Fallback fb : new Fallback[]{null, (id, bmp) -> { throw broken; }}) {
            try { router(List.of(a, b), null, fb, Router.DEFAULT_CALL_DEADLINE_MS).run("clip", null); fail(); }
            catch (GatewayUnavailableException e) {
                assertSame(b.error, e.getCause());
                assertEquals(null, e.code());       // not "busy": hub b may have run it
                assertEquals(0, e.status());
                if (fb != null) assertSame(broken, e.getSuppressed()[0]);
            }
        }
    }

    @Test public void duplicateRequestIsNeverRetriedUnderANewId() throws Exception {
        // the same hub under a second URL already has this id: it ran (or runs) there, so nothing else is tried
        Hub a = new Hub("https://hub.example"), b = new Hub("https://192.0.2.10:8443");
        a.error = OutcomeUnknownException.afterSend("https://hub.example", new GatewayException("duplicate_request", 409, "seen"));
        try { router(List.of(a, b), null, null, Router.DEFAULT_CALL_DEADLINE_MS).run("clip", null); fail(); }
        catch (GatewayUnavailableException e) {
            assertTrue(e.getCause() instanceof OutcomeUnknownException);
            assertEquals("duplicate_request", e.code());
            assertEquals(409, e.status());
        }
        assertEquals(1, a.ids.size());
        assertEquals(0, b.runs.get());
    }

    @Test public void aDirectReadTimeoutDoesNotGoToTheRelay() throws Exception {
        Hub relay = new Hub("https://hub.example");
        List<String> calls = new ArrayList<>();
        DirectClient.NodeCaller node = (url, pin, ticket, receipt, model, jpeg, connectMs, readMs) -> {
            calls.add(url);
            throw readTimeout(url);
        };
        DirectClient.Hub routes = new DirectClient.Hub() {
            @Override public String label() { return "https://hub.example"; }
            @Override public String route(String body) throws IOException {
                try {
                    JSONArray a = new JSONArray();
                    for (String u : new String[]{"https://192.168.100.2:9443", "https://192.168.100.3:9443"})
                        a.put(new JSONObject().put("type", "direct").put("node", u.substring(8, 21)).put("url", u)
                                .put("certSha256", "aa".repeat(32)).put("ticket", "T-" + u.length()));
                    return new JSONObject().put("candidates", a).toString();
                } catch (org.json.JSONException e) { throw new IOException(e); }
            }
        };
        DirectClient d = new DirectClient(List.of(routes), node, b -> new byte[]{1}, () -> new DirectClient.LocalNet(
                List.of("192.168.100.78"), List.of("192.168.100.0/24")), now::get, 300, 30_000);
        try { router(List.of(relay), d, null, Router.DEFAULT_CALL_DEADLINE_MS).run("clip", null); fail(); }
        catch (GatewayUnavailableException e) { assertTrue(e.getCause() instanceof OutcomeUnknownException); }
        assertEquals(List.of("https://192.168.100.2:9443"), calls);   // not the second node either
        assertEquals(0, relay.runs.get());
        assertTrue(relay.ids.isEmpty());
    }

    @Test public void errorsAfterSendAreClassified() {
        String w = "https://hub.example";
        assertTrue(OutcomeUnknownException.afterSend(w, new SocketTimeoutException("Read timed out")) instanceof OutcomeUnknownException);
        assertTrue(OutcomeUnknownException.afterSend(w, new java.net.SocketException("Connection reset")) instanceof OutcomeUnknownException);
        assertTrue(OutcomeUnknownException.afterSend(w, new GatewayException("protocol", 200, "answer larger than 4 MB"))
                instanceof OutcomeUnknownException);                    // a 2xx answer: it ran
        assertTrue(OutcomeUnknownException.afterSend(w, new GatewayException("duplicate_request", 409, "seen"))
                instanceof OutcomeUnknownException);
        GatewayException busy = new GatewayException("busy", 429, "queue full"), down = new GatewayException("node_error", 502, "lost");
        assertSame(busy, OutcomeUnknownException.afterSend(w, busy));   // an error answer is final and not charged
        assertSame(down, OutcomeUnknownException.afterSend(w, down));
        PaymentRequiredException pay = new PaymentRequiredException("insufficient_credits", "empty");
        assertSame(pay, OutcomeUnknownException.afterSend(w, pay));
        java.io.InterruptedIOException stop = new java.io.InterruptedIOException("interrupted");
        assertSame(stop, OutcomeUnknownException.afterSend(w, stop));
    }

    @Test public void theRelayWaitsLongerThanTheHubsOwnLimit() {
        assertTrue(GatewayClient.RELAY_READ_MS > GatewayClient.HUB_REQUEST_TIMEOUT_MS);
        assertTrue(GatewayClient.RELAY_READ_MS >= 95_000);                   // the hub's default writeSec
        assertEquals(GatewayClient.RELAY_READ_MS, HttpsTransport.relayReadMs(30_000));   // the old 30 s default
        assertEquals(200_000, HttpsTransport.relayReadMs(200_000));
        HttpsTransport t = new HttpsTransport("https://hub.example", "t".repeat(40), null, 3_000, 30_000);
        assertEquals(3_000L + GatewayClient.RELAY_READ_MS, t.maxAttemptMs());
        assertTrue(Router.DEFAULT_CALL_DEADLINE_MS >= t.maxAttemptMs());
    }

    @Test public void noAttemptStartsThatWouldEndAfterTheDeadline() throws Exception {
        Hub slow = new Hub("https://hub-a.example"), next = new Hub("https://hub-b.example");
        slow.maxAttemptMs = 103_000;
        next.maxAttemptMs = 103_000;
        Result res = router(List.of(slow, next), null, LOCAL, 60_000).run("clip", null);
        assertEquals(Path.FALLBACK, res.path());
        assertEquals(0, slow.ids.size() + next.ids.size());

        // hub a fails after 50 s with an error answer: hub b would end after the 150 s deadline, so it is skipped
        Hub a = new Hub("https://hub-a.example") {
            @Override public Result run(String id, Bitmap b, String requestId) throws IOException {
                now.addAndGet(50_000);
                return super.run(id, b, requestId);
            }
        };
        a.error = new GatewayException("node_error", 502, "lost");
        a.maxAttemptMs = 103_000;
        try { router(List.of(a, next), null, null, 150_000).run("clip", null); fail(); }
        catch (GatewayUnavailableException e) {
            assertNotNull(e.getMessage());
            assertTrue(e.getMessage(), e.getMessage().contains("https://hub-b.example: skipped, the call's 150 s deadline"));
        }
        assertEquals(1, a.ids.size());
        assertEquals(0, next.ids.size());
    }
}
