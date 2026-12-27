// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.peer;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.io.IOException;
import java.net.URL;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

public class EgressAndDiscoveryTest {
    static final Peer TV = Peer.of("tv", "https://192.168.100.2:9443", "p".repeat(40), "a".repeat(64));

    @Test public void nodeRequestsGoThroughTheBoundNetwork() throws Exception {
        HttpsPeerTransport t = new HttpsPeerTransport();
        assertFalse(t.bound());
        List<URL> opened = new ArrayList<>();
        t.bindTo(u -> { opened.add(u); throw new IOException("bound network used"); });
        assertTrue(t.bound());
        try { t.send(TV, "GET", "/v1/models", Collections.emptyMap(), null, 1000); fail(); }
        catch (IOException e) { assertEquals("bound network used", e.getMessage()); }
        assertEquals("https://192.168.100.2:9443/v1/models", opened.get(0).toString());
        t.bindTo(null);
        assertFalse(t.bound());
    }

    @Test public void nodesAreListedByKindAndDropOutOnceKnown() throws Exception {
        List<Peer> known = new ArrayList<>();
        DiscoveredGateways d = new DiscoveredGateways(() -> known);
        d.found(DiscoveredGateways.NODE, "Living Room TV", "192.168.100.2", 9443, "Living Room TV", "0.3", "a".repeat(64));
        d.found(DiscoveredGateways.HUB, "Living Room TV", "192.168.100.9", 8443, "other hub", "0.3", "c".repeat(64));
        assertEquals(2, d.list().size());
        assertEquals("node", d.json().getJSONObject(0).getString("kind"));
        known.add(TV);                       // e.g. it registered with this hub
        assertEquals(1, d.list().size());
        d.lost(DiscoveredGateways.HUB, "Living Room TV");
        assertEquals(0, d.list().size());
    }
}
