// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.debug;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;

import org.json.JSONObject;
import org.junit.Test;

import java.util.List;

public class BenchStatsTest {
    @Test public void percentilesPerPath() throws Exception {
        BenchStats s = new BenchStats();
        for (int i = 1; i <= 20; i++) s.ok(i, "direct", i * 10, "tv", "https://192.168.100.2:9443", i);
        s.ok(21, "relay", 400, "tv", "https://ai.example.com", 30);
        s.error(22, 5, "boom");
        JSONObject sum = s.summary();
        assertEquals(20, sum.getJSONObject("direct").getInt("n"));
        assertEquals(100, sum.getJSONObject("direct").getLong("p50"));
        assertEquals(190, sum.getJSONObject("direct").getLong("p95"));
        assertEquals(400, sum.getJSONObject("relay").getLong("p95"));
        assertEquals(1, sum.getInt("errors"));
        assertEquals(22, s.requests().length());
        assertEquals(-1, BenchStats.percentile(List.of(), 50));
        BenchStats b = new BenchStats();
        b.ok(0, "direct", 60, "tv", "u", 20, 30, 28);
        b.ok(1, "direct", 40, "tv", "u", 20, 0, 38);
        JSONObject d = b.summary().getJSONObject("direct");
        assertEquals(0, d.getLong("routeP50"));
        assertEquals(28, d.getLong("callP50"));
        assertEquals(20, d.getLong("serverP50"));
    }

    @Test public void hubFromGatewayConf() {
        assertEquals("https://ai.example.com", BenchStats.hubBase("{\"hub\":{\"url\":\"wss://ai.example.com/v1/nodes/connect\"}}"));
        assertEquals("https://hub:8443", BenchStats.hubBase("{\"hub\":{\"url\":\"wss://hub:8443/v1/nodes/connect\"}}"));
        assertNull(BenchStats.hubBase("{\"hub\":{\"url\":\"ws://192.168.50.20:8080/v1/nodes/connect\"}}"));
        assertNull(BenchStats.hubBase("{}"));
        assertNull(BenchStats.hubBase("nope"));
    }
}
