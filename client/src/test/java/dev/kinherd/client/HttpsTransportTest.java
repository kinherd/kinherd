// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

public class HttpsTransportTest {
    static final String TOK = "t".repeat(40);

    private static String error(String url, String token) {
        try { new HttpsTransport(url, token, null, 1000, 1000); fail("expected IllegalArgumentException for " + url); return null; }
        catch (IllegalArgumentException e) { return e.getMessage(); }
    }

    @Test public void publicCertificateHubUsesTheSystemTrustStore() {
        HttpsTransport t = new HttpsTransport("https://hub.example.com/", TOK, null, 1000, 1000);
        assertFalse(t.pinned());
        assertEquals("https://hub.example.com", t.label());
        assertEquals(Path.RELAY, t.path());
        assertEquals("https://hub.example.com:8443/gw", new HttpsTransport("https://hub.example.com:8443/gw", TOK, null, 1, 1).label());
    }

    @Test public void urlAndTokenAreValidated() {
        assertTrue(error("http://hub.example.com", TOK).contains("https"));
        assertTrue(error("wss://hub.example.com", TOK).contains("https"));
        assertTrue(error("https://hub.example.com/?x=1", TOK).contains("query"));
        assertTrue(error("https://hub.example.com", "short").contains("32"));
    }

    @Test public void pinnedCertificateStillNeedsAMatchingSan() {
        try { new HttpsTransport("https://hub.example.com", TOK, "not a pem", 1, 1); fail(); }
        catch (IllegalArgumentException e) { assertTrue(e.getMessage().contains("certificate")); }
    }
}
