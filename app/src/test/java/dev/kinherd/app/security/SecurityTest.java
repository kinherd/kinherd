// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.security;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.util.concurrent.atomic.AtomicLong;

public class SecurityTest {
    static final String MAC = "m".repeat(40), HA = "h".repeat(32), SHORT = "s".repeat(31);

    static TokenStore store() throws Exception {
        JSONObject t = new JSONObject()
                .put(MAC, "mac")
                .put(HA, new JSONObject().put("client", "homeassistant").put("models", new JSONArray().put("clip-l14-336")).put("ratePerMinute", 30))
                .put(SHORT, "tooshort")
                .put("x".repeat(40), new JSONObject().put("client", "bad name!"))
                .put("y".repeat(40), new JSONObject().put("client", "nomodels").put("models", new JSONArray()))
                .put("z".repeat(40), 42);
        return TokenStore.parse(t, 120);
    }

    @Test public void parsesBothFormsAndSkipsInvalid() throws Exception {
        TokenStore s = store();
        assertEquals(2, s.size());
        assertEquals(4, s.warnings().size());
        assertTrue(s.warnings().stream().anyMatch(w -> w.contains("(tooshort): token shorter than 32")));
        for (String w : s.warnings()) { assertFalse(w.contains(SHORT)); assertFalse(w.contains("x".repeat(40))); }
    }

    @Test public void authenticatesAndScopes() throws Exception {
        TokenStore s = store();
        ClientToken mac = s.authenticate("Bearer " + MAC);
        assertEquals("mac", mac.client);
        assertTrue(mac.allows("anything"));
        assertEquals(120, mac.ratePerMinute);
        ClientToken ha = s.authenticate("bearer " + HA + "  ");
        assertEquals("homeassistant", ha.client);
        assertTrue(ha.allows("clip-l14-336"));
        assertFalse(ha.allows("other"));
        assertEquals(30, ha.ratePerMinute);
    }

    @Test public void rejectsBadCredentials() throws Exception {
        TokenStore s = store();
        assertNull(s.authenticate(null));
        assertNull(s.authenticate(MAC));
        assertNull(s.authenticate("Basic " + MAC));
        assertNull(s.authenticate("Bearer " + SHORT));
        assertNull(s.authenticate("Bearer " + MAC.substring(1)));
        assertNull(s.authenticate("Bearer "));
    }

    @Test public void rateLimiterSlidingWindow() {
        AtomicLong now = new AtomicLong(0);
        RateLimiter r = new RateLimiter(now::get);
        for (int i = 0; i < 3; i++) { assertTrue(r.tryAcquire("a", 3)); now.addAndGet(10_000); }
        assertFalse(r.tryAcquire("a", 3));
        assertTrue(r.tryAcquire("b", 3)); // independent keys
        assertEquals(30, r.retryAfterSeconds("a", 3));
        now.set(60_000); // first hit (t=0) leaves the window
        assertTrue(r.tryAcquire("a", 3));
        assertFalse(r.tryAcquire("a", 3));
        assertEquals(0, r.retryAfterSeconds("c", 3));
    }

    @Test public void privateAddresses() {
        for (String ip : new String[]{"192.168.100.2", "10.0.0.1", "172.16.5.5", "127.0.0.1", "169.254.1.1", "fe80::1", "fd12::1", "::1"})
            assertTrue(ip, NetworkPolicy.isPrivateAddress(ip));
        for (String ip : new String[]{"8.8.8.8", "172.32.0.1", "2001:db8::1", "", null, "localhost", "example.com"})
            assertFalse(String.valueOf(ip), NetworkPolicy.isPrivateAddress(ip));
    }
}
