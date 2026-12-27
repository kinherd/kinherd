// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.util.List;

public class PeerTest {
    static final String TOK = "k".repeat(40), FP = "AB:".repeat(31) + "AB";

    @Test public void normalisesAValidPeer() {
        Peer p = Peer.of("tv", "https://192.168.100.2:8443/", TOK, FP);
        assertEquals("https://192.168.100.2:8443", p.url);
        assertEquals("ab".repeat(32), p.certSha256);
        assertEquals("192.168.100.2", p.host);
        assertEquals(8443, p.port);
        assertTrue(!p.toString().contains(TOK));
    }

    @Test public void rejectsBadFields() {
        String[][] bad = {
                {"t v", "https://1.2.3.4:1", TOK, FP, "name"},
                {"tv", "http://1.2.3.4:8443", TOK, FP, "url"},
                {"tv", "https://1.2.3.4", TOK, FP, "url"},
                {"tv", "https://1.2.3.4:8443/v1", TOK, FP, "url"},
                {"tv", "https://1.2.3.4:8443", "short", FP, "token"},
                {"tv", "https://1.2.3.4:8443", "x".repeat(31) + " ", FP, "token"},
                {"tv", "https://1.2.3.4:8443", TOK, "abc", "certSha256"},
        };
        for (String[] b : bad) {
            try { Peer.of(b[0], b[1], b[2], b[3]); fail(String.join(",", b)); }
            catch (IllegalArgumentException e) {
                assertTrue(e.getMessage(), e.getMessage().startsWith(b[4]));
                assertTrue(!e.getMessage().contains(TOK));
            }
        }
    }

    @Test public void discoveredExcludesSelfAndConfiguredPeers() {
        DiscoveredGateways d = new DiscoveredGateways(List.of(Peer.of("tv", "https://192.168.100.2:8443", TOK, "a".repeat(64))));
        d.setSelfCert("b".repeat(64));
        d.found("self", "192.168.100.78", 8443, "phone", "0.3", "b".repeat(64));
        d.found("tv-by-cert", "10.0.0.5", 9999, "tv", "0.3", "a".repeat(64));
        d.found("tv-by-addr", "192.168.100.2", 8443, "tv", "0.3", null);
        d.found("mac", "192.168.100.9", 8443, "mac", "0.3", "not-a-hash");
        assertEquals(1, d.list().size());
        assertEquals("mac", d.list().get(0).name);
        assertEquals(null, d.list().get(0).certSha256);
        d.lost("mac");
        assertEquals(0, d.json().length());
    }

    @Test public void fingerprintIsLowerHexSha256() {
        assertEquals("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", Fingerprint.sha256Hex(new byte[0]));
    }
}
