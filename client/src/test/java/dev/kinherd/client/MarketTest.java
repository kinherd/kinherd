// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

/** Marketplace answers and errors on the relay, and the latency-aware direct / relay choice. */
public class MarketTest {
    static final String ANSWER = "{\"model\":{\"id\":\"clip\",\"version\":\"1\"},\"output\":{\"embedding\":[1,0]},\"ms\":30,"
            + "\"servedBy\":\"tv\",\"price\":{\"credits\":0.0125,\"listing\":4},\"charged\":0.0125}";

    @Test public void relayedAnswersCarryPriceAndCharged() throws Exception {
        Result r = Json.result(ANSWER, 200, Path.RELAY, "https://hub");
        assertEquals(0.0125, r.price(), 1e-12);
        assertEquals(0.0125, r.charged(), 1e-12);
        Result free = Json.result(ANSWER.replace(",\"price\":{\"credits\":0.0125,\"listing\":4},\"charged\":0.0125", ""), 200, Path.RELAY, "h");
        assertNull(free.price());
        assertNull(free.charged());
    }

    @Test public void paymentErrorsAreTyped() {
        for (String code : new String[]{"insufficient_credits", "max_price_exceeded"}) {
            try {
                Json.parse("{\"error\":{\"code\":\"" + code + "\",\"message\":\"m\"}}", 402);
                fail();
            } catch (GatewayException e) {
                assertTrue(e instanceof PaymentRequiredException);
                assertEquals(code, e.code);
                assertEquals(code.startsWith("insufficient"), ((PaymentRequiredException) e).insufficientCredits());
            }
        }
    }

    @Test public void duplicateRequestIsRetriedOnceWithANewId() throws Exception {
        List<String> ids = new ArrayList<>();
        AtomicInteger n = new AtomicInteger();
        Result ok = HttpsTransport.withRequestId(id -> {
            ids.add(id);
            if (ids.size() == 1) throw new GatewayException("duplicate_request", 409, "seen");
            return Json.result(ANSWER, 200, Path.RELAY, "h");
        }, () -> "id-" + n.incrementAndGet());
        assertEquals(List.of("id-1", "id-2"), ids);
        assertEquals("tv", ok.servedBy());
        try {
            HttpsTransport.withRequestId(id -> { throw new GatewayException("duplicate_request", 409, "seen"); }, () -> "x");
            fail();
        } catch (GatewayException e) { assertEquals(409, e.status); }   // only once
    }

    @Test public void routerSurfacesPaymentErrorsOrUsesTheFallback() throws Exception {
        RouterTest.Fake hub = new RouterTest.Fake(Path.RELAY, "https://hub") {
            @Override public Result run(String id, android.graphics.Bitmap b) throws java.io.IOException {
                throw new PaymentRequiredException("insufficient_credits", "wallet empty");
            }
        };
        hub.with("clip", "1", "peer:tv");
        Router r = new Router(List.of(hub), null, null, Collections.emptyMap(), () -> 0L, 30_000, 30_000, 300_000);
        try { r.run("clip", null); fail(); }
        catch (PaymentRequiredException e) { assertTrue(e.insufficientCredits()); }
        Router withFallback = new Router(List.of(hub), null, (id, b) -> Result.ofEmbedding(id, "1", new float[]{1}, "app"),
                Collections.emptyMap(), () -> 0L, 30_000, 30_000, 300_000);
        Result f = withFallback.run("clip", null);
        assertEquals(Path.FALLBACK, f.path());
        assertEquals("fallback: insufficient_credits", f.reason());
    }

    // ---- PathChooser ----

    final AtomicLong now = new AtomicLong(1_000_000);

    @Test public void fasterPathWinsWithHysteresis() {
        PathChooser c = new PathChooser();
        PathChooser.Decision d = c.choose("m", true, true, now.get());
        assertTrue(d.directFirst);
        assertEquals("direct: first try", d.reason);
        c.record("m", Path.DIRECT, 200, now.get());
        c.record("m", Path.RELAY, 180, now.get());          // relay faster, but by less than 15 %
        d = c.choose("m", true, true, now.get());
        assertTrue(d.reason, d.directFirst);
        assertTrue(d.reason, d.reason.startsWith("direct: kept, within 15%"));
        for (int i = 0; i < 5; i++) c.record("m", Path.RELAY, 100, now.get());
        d = c.choose("m", true, true, now.get());
        assertTrue(!d.directFirst);
        assertTrue(d.reason, d.reason.startsWith("relay: faster ("));
        for (int i = 0; i < 10; i++) c.record("m", Path.DIRECT, 40, now.get());
        d = c.choose("m", true, true, now.get());
        assertTrue(d.reason, d.directFirst);
        assertTrue(d.reason, d.reason.matches("direct: faster \\(\\d+ vs \\d+ ms\\)"));
    }

    @Test public void theSlowerPathIsReprobed() {
        PathChooser c = new PathChooser();
        c.record("m", Path.DIRECT, 50, now.get());
        c.record("m", Path.RELAY, 120, now.get());
        int probes = 0;
        for (int i = 0; i < 40; i++) {
            PathChooser.Decision d = c.choose("m", true, true, now.get());
            if (!d.directFirst) { probes++; assertTrue(d.reason, d.reason.startsWith("relay: probe")); }
        }
        assertEquals(2, probes);                             // 1 in 20
        now.addAndGet(PathChooser.PROBE_MS);
        c.record("m", Path.DIRECT, 50, now.get());
        assertTrue(c.choose("m", true, true, now.get()).reason.startsWith("relay: probe")); // relay sample too old
    }

    @Test public void onePathOnly() {
        PathChooser c = new PathChooser();
        assertTrue(!c.choose("m", false, true, 0).directFirst);
        assertTrue(c.choose("m", true, false, 0).directFirst);
        c.record("m", Path.IPC, 5, 0);
        assertNull(c.ewma("m", Path.DIRECT));
    }
}
