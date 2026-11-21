// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

import java.util.HashMap;
import java.util.List;
import java.util.Map;

/** mDNS answers (docs/NODE_PROTOCOL.md "LAN-first"): validation, display, and pairing bound to the confirmed pin. */
public class DiscoveredHubTest {
    static final String FP = "3f".repeat(32);

    static Map<String, String> txt(String... kv) {
        Map<String, String> m = new HashMap<>();
        for (int i = 0; i < kv.length; i += 2) m.put(kv[i], kv[i + 1]);
        return m;
    }

    @Test public void parsesAValidAnnouncement() {
        DiscoveredHub h = DiscoveredHub.parse("home-hub", 8443, List.of("192.168.20.20", "203.0.113.5", "fd00:0:0:0:0:0:0:20", "fe80::1%wlan0", "100.64.0.1"),
                txt("v", "1", "name", "Home hub", "fp", FP.toUpperCase(), "pub", "https://ai.example.com/", "port", "8443", "ver", "v1"));
        assertNotNull(h);
        assertEquals("Home hub", h.name);
        assertEquals(FP, h.certSha256);
        assertEquals(List.of("192.168.20.20", "fd00:0:0:0:0:0:0:20"), h.addrs);
        assertEquals("https://ai.example.com", h.publicUrl);
        // pairing goes to the LAN listener (pinned), never to the announced public URL
        assertEquals("https://192.168.20.20:8443", h.pairUrl());
        assertEquals(List.of("wss://192.168.20.20:8443/v1/nodes/connect", "wss://[fd00:0:0:0:0:0:0:20]:8443/v1/nodes/connect"), h.lanUrls());
    }

    @Test public void refusesBrokenOrHostileAnnouncements() {
        List<String> a = List.of("192.168.1.2");
        assertNull(DiscoveredHub.parse("x", 8443, a, txt("fp", FP)));                       // no v=1
        assertNull(DiscoveredHub.parse("x", 8443, a, txt("v", "1", "fp", "abc")));          // short fp
        assertNull(DiscoveredHub.parse("x", 0, a, txt("v", "1", "fp", FP)));                // no port
        assertNull(DiscoveredHub.parse("x", 8443, List.of("8.8.8.8"), txt("v", "1", "fp", FP))); // no private address
        assertNull(DiscoveredHub.parse("x", 8443, a, txt("v", "1", "fp", FP, "pub", "javascript:alert(1)")));
        assertNull(DiscoveredHub.parse("x", 8443, a, txt("v", "1", "fp", FP, "pub", "https://u@x")));
        for (String bad : new String[]{"evil\u001b[2Khub", "a‮buh", "x⁦y", "tab\tname", "c1\u0085", "del\u007f", "z".repeat(64), "lrm‎"}) {
            assertNull(bad, DiscoveredHub.parse("ok", 8443, a, txt("v", "1", "fp", FP, "name", bad)));
            assertNull(bad, DiscoveredHub.parse(bad, 8443, a, txt("v", "1", "fp", FP)));
        }
        assertNotNull(DiscoveredHub.parse("Küche", 8443, a, txt("v", "1", "fp", FP)));
    }

    @Test public void theFingerprintIsShownInFull() {
        String f = DiscoveredHub.fingerprint(FP);
        assertEquals(16, f.split("-").length);
        assertEquals(FP.toUpperCase(), f.replace("-", ""));
    }

    @Test public void discoveredPayloadPinsTheConfirmedCertificate() {
        DiscoveredHub h = DiscoveredHub.parse("x", 8443, List.of("192.168.1.2"), txt("v", "1", "fp", FP, "pub", "https://ai.example.com"));
        PairingPayload p = PairingPayload.discovered(h, "k7tq-3mza");
        assertTrue(p.discovered);
        assertEquals("https://192.168.1.2:8443", p.hub);
        assertEquals(FP, p.hubCertSha256);
        assertEquals("K7TQ3MZA", p.code);
        assertTrue(PairingPayload.discovered(h, "").deviceFlow());
        assertFalse(PairingPayload.of("https://ai.example.com", "K7TQ3MZA").discovered);
        assertThrows(IllegalArgumentException.class, () -> PairingPayload.discovered(h, "!!"));
    }

    @Test public void aDiscoveredAnswerMayNameThePublicUrlButOnlyOverWss() throws Exception {
        HubPin.checkDiscoveredAnswer("wss://ai.example.com/v1/nodes/connect");
        HubPin.checkDiscoveredAnswer("wss://192.168.1.2:8443/v1/nodes/connect");
        assertThrows(HubPin.RepointException.class, () -> HubPin.checkDiscoveredAnswer("ws://192.168.1.2:8080/v1/nodes/connect"));
        assertThrows(HubPin.RepointException.class, () -> HubPin.checkDiscoveredAnswer("https://x"));
        assertThrows(HubPin.RepointException.class, () -> HubPin.checkDiscoveredAnswer(null));
    }
}
