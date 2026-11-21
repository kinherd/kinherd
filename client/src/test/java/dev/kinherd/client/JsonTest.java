// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.util.List;

public class JsonTest {
    @Test public void parsesEmbeddingRun() throws Exception {
        Result r = Json.result("{\"model\":{\"id\":\"clip\",\"version\":\"1\"},\"output\":{\"embedding\":[0.6,0.8]},\"ms\":42,"
                + "\"backend\":\"npu\",\"servedBy\":\"tv\",\"via\":\"pixel\"}", 200, Path.RELAY, "https://x");
        assertTrue(r.isEmbedding());
        assertEquals(0.8f, r.embedding()[1], 0);
        assertEquals("clip", r.modelId());
        assertEquals("1", r.modelVersion());
        assertEquals("npu", r.backend());
        assertEquals("tv", r.servedBy());
        assertEquals("pixel", r.via());
        assertEquals(42, r.ms());
        assertEquals(Path.RELAY, r.path());
    }

    @Test public void parsesLabels() throws Exception {
        Result r = Json.result("{\"model\":{\"id\":\"pets\",\"version\":\"2\"},\"output\":{\"labels\":[{\"label\":\"dog\",\"score\":0.9}]},"
                + "\"backend\":\"cpu\",\"servedBy\":\"pixel\"}", 200, Path.IPC, "ipc");
        assertNull(r.embedding());
        assertEquals("dog", r.labels().get(0).label);
        assertNull(r.via());
    }

    @Test public void errorsBecomeGatewayExceptions() {
        try { Json.result("{\"error\":{\"code\":\"busy\",\"message\":\"queue full\"}}", 429, Path.RELAY, "x"); fail(); }
        catch (GatewayException e) { assertEquals("busy", e.code); assertEquals(429, e.status); }
        try { Json.result("<html>", 502, Path.RELAY, "x"); fail(); }
        catch (GatewayException e) { assertEquals("protocol", e.code); }
        try { Json.models("{\"error\":{\"code\":\"unavailable\",\"message\":\"starting\"}}", 0, Path.IPC, "ipc"); fail(); }
        catch (GatewayException e) { assertEquals("unavailable", e.code); }
    }

    @Test public void parsesModelsWithLocation() throws Exception {
        List<ModelInfo> m = Json.models("{\"models\":[{\"id\":\"clip\",\"version\":\"1\",\"backend\":null},"
                + "{\"id\":\"yolo\",\"version\":\"3\",\"location\":\"peer:tv\"}],\"servedBy\":\"pixel\"}", 200, Path.RELAY, "u");
        assertEquals(2, m.size());
        assertTrue(m.get(0).isLocal()); // older gateways send no location
        assertNull(m.get(0).backend);
        assertEquals("peer:tv", m.get(1).location);
    }
}
