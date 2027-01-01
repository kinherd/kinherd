// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.json.JSONObject;
import org.junit.Test;

import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

/** The "Local ✓ / Not on your network" indicator on results: IPC, direct and relayed answers (docs/SERVER.md). */
public class PathIndicatorTest {
    static final String RUN = "{\"model\":{\"id\":\"clip\",\"version\":\"1\"},\"output\":{\"embedding\":[0.6,0.8]},\"servedBy\":\"tv\"";

    @Test public void relayReadsTheHubsPathField() throws Exception {
        Result lan = Json.result(RUN + ",\"via\":\"home-hub\",\"path\":\"hub-lan\"}", 200, Path.RELAY, "https://hub");
        assertEquals("hub-lan", lan.pathDetail());
        assertTrue(lan.isLocal());
        assertEquals("local", lan.locality());
        Result pub = Json.result(RUN + ",\"path\":\"hub-public\"}", 200, Path.RELAY, "https://hub");
        assertEquals("hub-public", pub.pathDetail());
        assertFalse(pub.isLocal());
        assertEquals("cloud", pub.locality());
        assertTrue(pub.toString().contains("not on your network"));
    }

    @Test public void headerWinsAndOlderHubsAreUnknown() throws Exception {
        Result old = Json.result(RUN + "}", 200, Path.RELAY, "https://hub");
        assertNull(old.pathDetail());
        assertFalse(old.isLocal());
        assertNull(old.locality());
        assertEquals("hub-public", old.servedOn("hub-public").pathDetail());   // X-AIGW-Path-Detail
        assertEquals(old, old.servedOn(null));
    }

    @Test public void ipcIsLocal() throws Exception {
        Result r = Json.result(RUN + "}", 0, Path.IPC, "ipc");
        assertEquals("ipc", r.pathDetail());
        assertTrue(r.isLocal());
    }

    @Test public void pathSurvivesCopies() throws Exception {
        Result r = Json.result(RUN + ",\"path\":\"hub-lan\",\"price\":{\"credits\":0},\"charged\":0}", 200, Path.RELAY, "https://hub");
        assertEquals("hub-lan", r.pathDetail());
        assertEquals("hub-lan", r.because("relay: probe").timed(1, 2).priced(0.5).pathDetail());
    }

    @Test public void fallbackIsUnknown() {
        Result f = Result.ofEmbedding("clip", "1", new float[]{1}, "app-cpu");
        assertNull(f.pathDetail());
        assertFalse(f.isLocal());
    }

    @Test public void directPathFromCandidateOrUrl() throws Exception {
        assertEquals("direct-lan", DirectClient.pathOfUrl("https://192.168.100.2:9443"));
        assertEquals("direct-lan", DirectClient.pathOfUrl("https://10.0.0.5:9443/"));
        assertEquals("direct-lan", DirectClient.pathOfUrl("https://[fd00::5]:9443"));
        assertEquals("direct-lan", DirectClient.pathOfUrl("https://[fe80::1]:9443"));
        assertEquals("direct-public", DirectClient.pathOfUrl("https://203.0.113.2:9443"));
        assertEquals("direct-public", DirectClient.pathOfUrl("https://phone.local:9443"));   // never resolved
        assertEquals("direct-public", DirectClient.pathOfUrl("https://[2001:db8::1]:9443"));

        JSONObject c = DirectClientTest.cand("tv", "https://192.168.100.2:9443", DirectClientTest.PIN_A, "T1").put("path", "direct-public");
        String answer = DirectClientTest.route(c, DirectClientTest.cand("tv2", "https://10.0.0.2:9443", DirectClientTest.PIN_B, "T2"));
        List<DirectClient.Candidate> cs = DirectClient.parse(answer);
        assertEquals("direct-public", cs.get(0).path);   // the hub's word
        assertEquals("direct-lan", cs.get(1).path);      // from the URL
    }

    @Test public void directResultIsLocal() throws Exception {
        AtomicLong now = new AtomicLong(1_767_225_600_000L);
        String answer = DirectClientTest.route(DirectClientTest.cand("tv", "https://192.168.100.2:9443", DirectClientTest.PIN_A, "T1").put("path", "direct-lan"));
        DirectClient.Hub hub = new DirectClient.Hub() {
            @Override public String label() { return "https://ai.example.com"; }
            @Override public String route(String body) { return answer; }
        };
        DirectClient.NodeCaller node = (url, pin, ticket, receipt, model, jpeg, connectMs, readMs) ->
                new Result(new float[]{1, 0}, null, model, "1", "npu", "tv", null, Path.DIRECT, url, 7);
        DirectClient d = new DirectClient(List.of(hub), node, b -> new byte[]{1}, () -> new DirectClient.LocalNet(List.of("192.168.100.78"),
                List.of("192.168.100.0/24")), now::get, 300, 30_000);
        Result r = d.run("clip", null, null, new java.util.ArrayList<>(), null);
        assertEquals(Path.DIRECT, r.path());
        assertEquals("direct-lan", r.pathDetail());
        assertTrue(r.isLocal());
        assertTrue(Collections.singletonList(r).get(0).toString().contains("direct-lan, local"));
    }
}
