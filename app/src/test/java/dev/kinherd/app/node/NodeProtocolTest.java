// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.ReportedModelsTest;
import dev.kinherd.app.api.GatewayApiTest;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.sched.ModelStatus;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.Iterator;
import java.util.List;
import java.util.Map;

public class NodeProtocolTest {
    private static String b64(String s) { return Base64.getEncoder().encodeToString(s.getBytes(StandardCharsets.UTF_8)); }

    private static NodeProtocol.ProtocolException bad(String text) {
        try { NodeProtocol.parse(text); fail("expected ProtocolException for " + text); return null; }
        catch (NodeProtocol.ProtocolException e) { return e; }
    }

    @Test public void parsesWelcomeAndClampsTheHeartbeat() throws Exception {
        NodeProtocol.Welcome w = (NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\",\"hub\":\"home-hub\",\"heartbeatSec\":30}");
        assertEquals("home-hub", w.hub);
        assertEquals(30, w.heartbeatSec);
        assertEquals(5, ((NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\",\"hub\":\"h\",\"heartbeatSec\":1}")).heartbeatSec);
        assertEquals(300, ((NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\",\"heartbeatSec\":9999}")).heartbeatSec);
        NodeProtocol.Welcome bare = (NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\"}");
        assertEquals(30, bare.heartbeatSec);
        assertNull(bare.node);
        assertEquals(0, bare.maxInFlight);
        NodeProtocol.Welcome ext = (NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\",\"hub\":\"h\",\"node\":\"tv\",\"maxInFlight\":3}");
        assertEquals("tv", ext.node);
        assertEquals(3, ext.maxInFlight);
    }

    @Test public void parsesRunAndDecodesTheBody() throws Exception {
        NodeProtocol.Run r = (NodeProtocol.Run) NodeProtocol.parse(new JSONObject().put("type", "run").put("id", "req-1")
                .put("model", "clip-l14-336").put("contentType", "image/jpeg").put("bodyB64", b64("jpeg bytes")).put("extra", 1).toString());
        assertEquals("req-1", r.id);
        assertEquals("clip-l14-336", r.model);
        assertEquals("image/jpeg", r.contentType);
        assertArrayEquals("jpeg bytes".getBytes(StandardCharsets.UTF_8), r.body);
        // numeric ids are tolerated; line-wrapped base64 too
        NodeProtocol.Run n = (NodeProtocol.Run) NodeProtocol.parse("{\"type\":\"run\",\"id\":42,\"model\":\"m\",\"bodyB64\":\"YWJj\\r\\nZA==\"}");
        assertEquals("42", n.id);
        assertEquals("application/octet-stream", n.contentType);
        assertArrayEquals("abcd".getBytes(StandardCharsets.UTF_8), n.body);
    }

    @Test public void runPathIsKeptOnlyWhenKnown() throws Exception {
        String base = "{\"type\":\"run\",\"id\":\"r\",\"model\":\"m\",\"bodyB64\":\"YQ==\"";
        assertEquals("hub-lan", ((NodeProtocol.Run) NodeProtocol.parse(base + ",\"path\":\"hub-lan\"}")).path);
        assertEquals("hub-public", ((NodeProtocol.Run) NodeProtocol.parse(base + ",\"path\":\"hub-public\"}")).path);
        assertNull(((NodeProtocol.Run) NodeProtocol.parse(base + ",\"path\":\"<script>\"}")).path);
        assertNull(((NodeProtocol.Run) NodeProtocol.parse(base + "}")).path);
    }

    @Test public void malformedRunsKeepTheirIdSoTheHubGetsA400() {
        assertNull(bad("{\"type\":\"run\",\"model\":\"m\",\"bodyB64\":\"YQ==\"}").requestId);
        assertNull(bad("{\"type\":\"run\",\"id\":\"" + "x".repeat(129) + "\",\"model\":\"m\",\"bodyB64\":\"YQ==\"}").requestId);
        assertEquals("r", bad("{\"type\":\"run\",\"id\":\"r\",\"model\":\"Bad/Model\",\"bodyB64\":\"YQ==\"}").requestId);
        assertEquals("r", bad("{\"type\":\"run\",\"id\":\"r\",\"model\":\"m\"}").requestId);
        assertEquals("r", bad("{\"type\":\"run\",\"id\":\"r\",\"model\":\"m\",\"bodyB64\":\"%%%\"}").requestId);
        assertTrue(bad("not json").getMessage().contains("JSON"));
        assertTrue(bad("{\"hub\":\"x\"}").getMessage().contains("type"));
    }

    @Test public void unknownTypesAreTolerated() throws Exception {
        assertEquals("future", NodeProtocol.parse("{\"type\":\"future\",\"x\":1}").type);
        assertTrue(NodeProtocol.parse("{\"type\":\"benchmark\"}") instanceof NodeProtocol.BenchmarkRequest);
    }

    @Test public void buildsHelloHeartbeatResultAndBenchmark() throws Exception {
        List<ModelStatus> snap = List.of(
                new ModelStatus(GatewayApiTest.pkg("clip", true).manifest, ModelStatus.State.LOADED, "litert-gpu", null, 2, 3, 0),
                new ModelStatus(GatewayApiTest.pkg("pets", false).manifest, ModelStatus.State.UNLOADED, null, null, 0, 0, 0));
        JSONArray models = NodeProtocol.models(snap, Map.of());
        JSONObject m0 = models.getJSONObject(0);
        assertEquals("clip", m0.getString("id"));
        assertEquals("7", m0.getString("version"));
        assertEquals("image-embedding", m0.getString("task"));
        assertEquals("litert-gpu", m0.getString("backend"));
        assertEquals("loaded", m0.getString("state"));
        assertEquals(10, m0.getInt("memoryMB"));          // optional extras the hub's /v1/models can show
        assertTrue(m0.has("input") && m0.has("output") && m0.has("name"));
        assertTrue(models.getJSONObject(1).isNull("backend"));

        JSONObject dev = new JSONObject().put("manufacturer", "Google").put("model", "Pixel 7 Pro").put("soc", "Google Tensor G2")
                .put("os", "Android 16").put("ramMB", 11800).put("accelerators", new JSONArray().put("gpu").put("npu").put("cpu"));
        JSONObject h = new JSONObject(NodeProtocol.hello("pixel-7-pro", "0.3-litert2", models, dev));
        assertEquals("hello", h.getString("type"));
        assertEquals("pixel-7-pro", h.getString("name"));
        assertEquals("0.3-litert2", h.getString("appVersion"));
        assertEquals(2, h.getJSONArray("models").length());
        assertEquals("Google Tensor G2", h.getJSONObject("device").getString("soc"));

        JSONObject hb = new JSONObject(NodeProtocol.heartbeat(models, 3));
        assertEquals("heartbeat", hb.getString("type"));
        assertEquals(3, hb.getInt("queue"));
        assertEquals(2, hb.getJSONArray("models").length());

        JSONObject res = new JSONObject(NodeProtocol.result("req-1", 200, "{\"model\":{\"id\":\"clip\"},\"ms\":12}"));
        assertEquals("result", res.getString("type"));
        assertEquals("req-1", res.getString("id"));
        assertEquals(200, res.getInt("status"));
        assertEquals(12, res.getJSONObject("body").getInt("ms"));

        JSONObject junk = new JSONObject(NodeProtocol.result("r", 200, "text/plain answer"));
        assertEquals(500, junk.getInt("status"));
        assertEquals("internal", junk.getJSONObject("body").getJSONObject("error").getString("code"));

        JSONObject busy = new JSONObject(NodeProtocol.error("r", 429, "busy", "later"));
        assertEquals(429, busy.getInt("status"));
        assertEquals(1, busy.getInt("retryAfter"));
        assertTrue(!res.has("retryAfter"));
        assertEquals(5, new JSONObject(NodeProtocol.result("r", 503, "{\"error\":{}}", 5)).getInt("retryAfter"));
        assertEquals("busy", busy.getJSONObject("body").getJSONObject("error").getString("code"));

        JSONObject b = new JSONObject(NodeProtocol.benchmark(new JSONArray().put(new JSONObject().put("model", "clip"))));
        assertEquals("benchmark", b.getString("type"));
        assertEquals("clip", b.getJSONArray("results").getJSONObject(0).getString("model"));
    }

    @Test public void onlyASignedPackageHasAManifestDigest() throws Exception {
        String sum = "ab".repeat(32);
        JSONObject unsigned = ReportedModelsTest.manifest("clip", "a".repeat(64));
        JSONObject signed = new JSONObject(unsigned.toString()).put("signature", new JSONObject().put("keyId", "9f5f41fe560113f7").put("sig", "c2ln"));
        for (ModelStatus.State st : ModelStatus.State.values()) {
            assertEquals(sum, entry(signed, st, Map.of("clip", sum)).getString("manifestSha256"));
            assertFalse(entry(unsigned, st, Map.of("clip", sum)).has("manifestSha256"));
        }
        assertFalse("manifest.json could not be read", entry(signed, ModelStatus.State.LOADED, Map.of("clip", "")).has("manifestSha256"));
        assertFalse(entry(signed, ModelStatus.State.LOADED, Map.of()).has("manifestSha256"));
        // the field is the only difference, in hello and in heartbeat
        JSONObject with = entry(signed, ModelStatus.State.LOADED, Map.of("clip", sum));
        JSONArray models = new JSONArray().put(with);
        assertEquals(sum, new JSONObject(NodeProtocol.hello("n", "1", models, null)).getJSONArray("models").getJSONObject(0).getString("manifestSha256"));
        assertEquals(sum, new JSONObject(NodeProtocol.heartbeat(models, 0)).getJSONArray("models").getJSONObject(0).getString("manifestSha256"));
        JSONObject without = entry(unsigned, ModelStatus.State.LOADED, Map.of());
        assertEquals(without.length() + 1, with.length());
        for (Iterator<String> k = without.keys(); k.hasNext(); ) {
            String key = k.next();
            assertEquals(key, String.valueOf(without.get(key)), String.valueOf(with.get(key)));
        }
    }

    private static JSONObject entry(JSONObject manifest, ModelStatus.State st, Map<String, String> sums) throws Exception {
        return NodeProtocol.models(List.of(new ModelStatus(ModelManifest.parse(manifest.toString()), st, null, null, 0, 0, 0)), sums).getJSONObject(0);
    }

    @Test public void welcomeSealAliasRoutesOnServingAndRunBind() throws Exception {
        NodeProtocol.Welcome w = (NodeProtocol.Welcome) NodeProtocol.parse(
                "{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30,\"sealAlias\":\"dev-abc\",\"routesOnServing\":true}");
        assertEquals("dev-abc", w.sealAlias);
        assertTrue(w.routesOnServing);
        NodeProtocol.Welcome old = (NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\",\"hub\":\"cell\",\"heartbeatSec\":30}");
        assertNull(old.sealAlias);
        assertTrue(!old.routesOnServing);
        String run = "{\"type\":\"run\",\"id\":\"r\",\"model\":\"clip\",\"bodyB64\":\"AA==\"";
        assertEquals("alias", ((NodeProtocol.Run) NodeProtocol.parse(run + ",\"bind\":\"alias\"}")).bind);
        assertEquals("name", ((NodeProtocol.Run) NodeProtocol.parse(run + "}")).bind);
        assertEquals("name", ((NodeProtocol.Run) NodeProtocol.parse(run + ",\"bind\":\"other\"}")).bind);
        assertEquals("[\"seal-alias\"]", new JSONObject(NodeProtocol.withFeatures("{\"type\":\"hello\"}", "seal-alias")).getJSONArray("features").toString());
    }

    @Test public void streamedRunsCancelFramesAndChunks() throws Exception {
        String run = "{\"type\":\"run\",\"id\":\"r1\",\"model\":\"gemma\",\"contentType\":\"application/json\",\"bodyB64\":\"e30=\"";
        assertTrue(((NodeProtocol.Run) NodeProtocol.parse(run + ",\"stream\":true}")).stream);
        assertTrue(!((NodeProtocol.Run) NodeProtocol.parse(run + "}")).stream);
        NodeProtocol.Incoming c = NodeProtocol.parse("{\"type\":\"cancel\",\"id\":\"r1\"}");
        assertEquals("r1", ((NodeProtocol.Cancel) c).id);
        assertEquals("7", ((NodeProtocol.Cancel) NodeProtocol.parse("{\"type\":\"cancel\",\"id\":7}")).id);
        assertTrue("a cancel without an id is ignored", NodeProtocol.parse("{\"type\":\"cancel\"}") instanceof NodeProtocol.Other);
        JSONObject f = new JSONObject(NodeProtocol.chunk("r\"1", "{\"object\":\"chat.completion.chunk\",\"choices\":[]}"));
        assertEquals("chunk", f.getString("type"));
        assertEquals("r\"1", f.getString("id"));
        assertEquals("chat.completion.chunk", f.getJSONObject("data").getString("object"));
        assertEquals("chat-stream", NodeProtocol.FEATURE_CHAT_STREAM);
        assertEquals("cancel", NodeProtocol.FEATURE_CANCEL);
    }
}
