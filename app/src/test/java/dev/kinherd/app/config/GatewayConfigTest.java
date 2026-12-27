// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.json.JSONObject;
import org.junit.Test;

public class GatewayConfigTest {
    static final String TOK = "t".repeat(32);

    static JSONObject minimal() throws Exception {
        return new JSONObject().put("keystore_password", "pw").put("tokens", new JSONObject().put(TOK, "mac"));
    }

    private static String error(JSONObject o) {
        try { GatewayConfig.parse(o.toString(), "Pixel"); fail("expected ConfigException"); return null; }
        catch (ConfigException e) { return e.getMessage(); }
    }

    @Test public void defaults() throws Exception {
        GatewayConfig c = GatewayConfig.parse(minimal().toString(), "Pixel 7 Pro");
        assertEquals("Pixel 7 Pro", c.name);
        assertEquals(8443, c.port);
        assertEquals(120, c.rateLimitPerMinute);
        assertEquals(4, c.queueSize);
        assertEquals(10 * 60_000L, c.idleUnloadMs);
        assertEquals(1500, c.memoryBudgetMB);
        assertEquals(10 * 1024 * 1024, c.maxBodyBytes);
        assertFalse(c.keepAwake);
        assertFalse(c.requireSignature);
        assertNull(c.defaultEmbeddingModel);
        assertEquals(1, c.tokens.size());
        assertTrue(c.warnings.isEmpty());
    }

    @Test public void overrides() throws Exception {
        GatewayConfig c = GatewayConfig.parse(minimal().put("name", " living-room-tv ").put("port", 9443).put("keepAwake", true)
                .put("idleUnloadMinutes", 0).put("memoryBudgetMB", 600).put("defaultEmbeddingModel", "clip-l14-336")
                .put("_comment", "ok").put("colour", "blue").toString(), "x");
        assertEquals("living-room-tv", c.name);
        assertEquals(9443, c.port);
        assertTrue(c.keepAwake);
        assertEquals(0, c.idleUnloadMs);
        assertEquals("clip-l14-336", c.defaultEmbeddingModel);
        assertEquals(java.util.List.of("colour: unknown key, ignored"), c.warnings);
    }

    @Test public void fatalProblems() throws Exception {
        assertTrue(error(new JSONObject()).startsWith("keystore_password: required"));
        assertTrue(error(minimal().put("port", 80)).startsWith("port: must be 1024..65535"));
        assertEquals("queueSize: must be a whole number", error(minimal().put("queueSize", "4")));
        assertEquals("keepAwake: must be true or false", error(minimal().put("keepAwake", "yes")));
        assertTrue(error(minimal().put("tokens", new JSONObject().put("short", "mac"))).startsWith("tokens: no usable token"));
        assertTrue(error(minimal().put("tokens", "x")).startsWith("tokens: object required"));
        try { GatewayConfig.parse("{", "x"); fail(); } catch (ConfigException e) { assertTrue(e.getMessage().contains("not valid JSON")); }
    }

    @Test public void ignoredTokensBecomeWarnings() throws Exception {
        GatewayConfig c = GatewayConfig.parse(minimal().put("tokens", new JSONObject().put(TOK, "mac").put("short", "tv")).toString(), "x");
        assertEquals(1, c.warnings.size());
        assertTrue(c.warnings.get(0).contains("(tv): token shorter"));
    }

    @Test public void peers() throws Exception {
        String peerTok = "q".repeat(40);
        org.json.JSONArray ps = new org.json.JSONArray().put(new JSONObject().put("name", "tv").put("url", "https://192.168.100.2:8443")
                .put("token", peerTok).put("certSha256", "a".repeat(64)).put("_note", "living room"));
        GatewayConfig c = GatewayConfig.parse(minimal().put("name", "phone").put("peers", ps).toString(), "Pixel");
        assertEquals(1, c.nodes.size());
        assertEquals("tv", c.nodes.get(0).name);
        assertTrue(c.warnings.isEmpty());
        assertTrue(GatewayConfig.parse(minimal().toString(), "Pixel").nodes.isEmpty());

        assertTrue(error(minimal().put("peers", "tv")).startsWith("peers:"));
        String e = error(minimal().put("peers", new org.json.JSONArray().put(new JSONObject().put("name", "tv")
                .put("url", "https://192.168.100.2:8443").put("token", "short-" + "x".repeat(10)).put("certSha256", "a".repeat(64)))));
        assertTrue(e, e.startsWith("peers[0].token"));
        assertFalse(e.contains("short-"));
        assertTrue(error(minimal().put("name", "tv").put("peers", ps)).contains("own name"));
        assertTrue(error(minimal().put("peers", new org.json.JSONArray().put(ps.get(0)).put(ps.get(0)))).contains("duplicate"));
        JSONObject extra = new JSONObject(ps.getJSONObject(0).toString()).put("colour", "red");
        assertTrue(GatewayConfig.parse(minimal().put("peers", new org.json.JSONArray().put(extra)).toString(), "Pixel")
                .warnings.contains("peers[0].colour: unknown key, ignored"));
    }

    static JSONObject hubBlock() throws Exception {
        return new JSONObject().put("url", "https://192.168.100.78:8443").put("token", "n".repeat(40)).put("certSha256", "b".repeat(64));
    }

    static org.json.JSONArray oneNode() throws Exception {
        return new org.json.JSONArray().put(new JSONObject().put("name", "tv").put("url", "https://192.168.100.2:9443")
                .put("token", "p".repeat(40)).put("certSha256", "a".repeat(64)));
    }

    @Test public void roleDefaultsToHubAndAcceptsNodesOrLegacyPeers() throws Exception {
        GatewayConfig c = GatewayConfig.parse(minimal().put("nodes", oneNode()).toString(), "Pixel");
        assertEquals(GatewayConfig.Role.HUB, c.role);
        assertEquals("tv", c.nodes.get(0).name);
        assertNull(c.hub);
        assertEquals("tv", GatewayConfig.parse(minimal().put("peers", oneNode()).toString(), "Pixel").nodes.get(0).name);
        assertTrue(error(minimal().put("nodes", oneNode()).put("peers", oneNode())).startsWith("nodes:"));
        assertTrue(error(minimal().put("nodes", "tv")).startsWith("nodes:"));
        assertTrue(error(minimal().put("role", "satellite")).startsWith("role:"));
        assertTrue(GatewayConfig.parse(minimal().put("hub", hubBlock()).toString(), "Pixel").warnings.get(0).startsWith("hub:"));
    }

    @Test public void nodeWithHubBlockNeedsNoTokens() throws Exception {
        JSONObject o = new JSONObject().put("keystore_password", "pw").put("role", "node").put("hub", hubBlock().put("transport", "https"));
        GatewayConfig c = GatewayConfig.parse(o.toString(), "TV");
        assertEquals(GatewayConfig.Role.NODE, c.role);
        assertEquals("https://192.168.100.78:8443", c.hub.url);
        assertEquals(0, c.tokens.size());
        assertTrue(c.nodes.isEmpty());
        assertTrue(c.warnings.isEmpty());
        assertTrue(error(new JSONObject(o.toString()).put("hub", hubBlock().put("transport", "https").put("token", "short"))).startsWith("hub.token"));
        assertTrue(error(new JSONObject(o.toString()).put("hub", hubBlock().put("path", "/x"))).startsWith("hub.path"));
        assertTrue(c.listen);
        assertNull(c.hubLink);
    }

    static JSONObject wsNode(String url) throws Exception {
        return new JSONObject().put("role", "node").put("name", "pixel-7-pro")
                .put("hub", new JSONObject().put("url", url).put("token", "n".repeat(40)));
    }

    @Test public void websocketIsTheDefaultHubTransportAndNeedsNoPortOrKeystore() throws Exception {
        GatewayConfig c = GatewayConfig.parse(wsNode("wss://hub.example.com/v1/nodes/connect").toString(), "Pixel");
        assertEquals(GatewayConfig.Role.NODE, c.role);
        assertNull(c.hub);
        assertEquals("wss://hub.example.com/v1/nodes/connect", c.hubLink.url);
        assertEquals("n".repeat(40), c.hubLink.token);
        assertNull(c.hubLink.certSha256);          // system trust store
        assertFalse(c.listen);                     // no inbound port by default
        assertEquals(0, c.tokens.size());
        assertTrue(c.warnings.toString(), c.warnings.isEmpty());
    }

    @Test public void websocketUrlForms() throws Exception {
        assertEquals("wss://hub.example.com/v1/nodes/connect", GatewayConfig.parse(wsNode("https://hub.example.com").toString(), "x").hubLink.url);
        assertEquals("wss://hub.example.com/v1/nodes/connect", GatewayConfig.parse(wsNode("wss://hub.example.com/").toString(), "x").hubLink.url);
        assertEquals("wss://10.0.0.5:8443/v1/nodes/connect", GatewayConfig.parse(wsNode("wss://10.0.0.5:8443").toString(), "x").hubLink.url);
        assertEquals("wss://h.example.com/gw/v1/nodes/connect",
                GatewayConfig.parse(wsNode("wss://h.example.com/gw/v1/nodes/connect").toString(), "x").hubLink.url);
        assertTrue(error(wsNode("ws://hub.example.com")).startsWith("hub.url"));      // TLS required
        assertTrue(error(wsNode("http://hub.example.com")).startsWith("hub.url"));
        assertTrue(error(wsNode("wss://hub.example.com/?a=1")).startsWith("hub.url"));
        JSONObject pinned = wsNode("wss://hub.example.com");
        pinned.getJSONObject("hub").put("certSha256", "AB:".repeat(31) + "AB");
        assertEquals("ab".repeat(32), GatewayConfig.parse(pinned.toString(), "x").hubLink.certSha256);
        pinned.getJSONObject("hub").put("certSha256", "abc");
        assertTrue(error(pinned).startsWith("hub.certSha256"));
        JSONObject shortTok = wsNode("wss://hub.example.com");
        shortTok.getJSONObject("hub").put("token", "short");
        assertTrue(error(shortTok).startsWith("hub.token"));
        JSONObject badTransport = wsNode("wss://hub.example.com");
        badTransport.getJSONObject("hub").put("transport", "mqtt");
        assertTrue(error(badTransport).startsWith("hub.transport"));
    }

    @Test public void listenIsOptionalForWebsocketNodesOnly() throws Exception {
        JSONObject both = wsNode("wss://hub.example.com").put("listen", true);
        assertTrue(error(both).startsWith("keystore_password"));   // listening needs the TLS keystore again
        GatewayConfig c = GatewayConfig.parse(both.put("keystore_password", "pw").toString(), "x");
        assertTrue(c.listen);
        assertTrue(error(minimal().put("listen", false)).startsWith("listen:"));                  // a hub must listen
        JSONObject https = new JSONObject().put("keystore_password", "pw").put("role", "node").put("listen", false)
                .put("hub", hubBlock().put("transport", "https"));
        assertTrue(error(https).startsWith("listen:"));                                            // the hub calls back
        assertEquals("listen: must be true or false", error(wsNode("wss://h.example.com").put("listen", "no")));
        GatewayConfig t = GatewayConfig.parse(wsNode("wss://h.example.com").put("tokens", new JSONObject()
                .put("h".repeat(40), new JSONObject().put("client", "phone-hub").put("hub", true))).toString(), "x");
        assertTrue(t.warnings.toString(), t.warnings.toString().contains("not used with \"listen\": false"));
    }

    @Test public void nodeNeedsAHubBlockOrAHubToken() throws Exception {
        JSONObject plain = minimal().put("role", "node");
        assertTrue(error(plain).startsWith("role node:"));
        JSONObject toks = new JSONObject().put("h".repeat(40), new JSONObject().put("client", "phone-hub").put("hub", true)).put(TOK, "mac");
        GatewayConfig c = GatewayConfig.parse(minimal().put("role", "node").put("tokens", toks).put("nodes", oneNode()).toString(), "TV");
        assertEquals(2, c.tokens.size());
        assertEquals(1, c.tokens.count(true, false));
        assertTrue(c.nodes.isEmpty());
        assertTrue(c.warnings.toString(), c.warnings.toString().contains("refused in node mode"));
        assertTrue(c.warnings.toString(), c.warnings.toString().contains("nodes: not used in node mode"));
    }

    @Test public void tokenRoleFlags() throws Exception {
        JSONObject toks = new JSONObject().put(TOK, "mac").put("n".repeat(40), new JSONObject().put("client", "tv").put("node", true))
                .put("x".repeat(40), new JSONObject().put("client", "bad").put("node", true).put("hub", true));
        GatewayConfig c = GatewayConfig.parse(minimal().put("tokens", toks).toString(), "Pixel");
        assertEquals(2, c.tokens.size());
        assertEquals(1, c.tokens.count(false, true));
        assertTrue(c.tokens.authenticate("Bearer " + "n".repeat(40)).node);
        assertFalse(c.tokens.authenticate("Bearer " + TOK).node);
        assertTrue(c.warnings.toString().contains("both"));
    }

    @Test public void directIsOnForWebsocketNodesOnly() throws Exception {
        GatewayConfig n = GatewayConfig.parse(wsNode("wss://hub.example.com").toString(), "Pixel");
        assertTrue(n.direct);
        assertEquals(9443, n.directPort);
        GatewayConfig off = GatewayConfig.parse(wsNode("wss://hub.example.com").put("direct", false).toString(), "Pixel");
        assertFalse(off.direct);
        assertEquals(9555, GatewayConfig.parse(wsNode("wss://hub.example.com").put("directPort", 9555).toString(), "Pixel").directPort);
        GatewayConfig hub = GatewayConfig.parse(minimal().put("direct", true).toString(), "Pixel");
        assertFalse(hub.direct);
        assertTrue(hub.warnings.toString().contains("direct"));
        assertFalse(GatewayConfig.parse(minimal().toString(), "Pixel").direct);
        assertTrue(error(wsNode("wss://hub.example.com").put("listen", true).put("keystore_password", "pw").put("port", 9443))
                .contains("directPort"));
        assertTrue(error(wsNode("wss://hub.example.com").put("direct", "yes")).contains("direct"));
        assertTrue(error(wsNode("wss://hub.example.com").put("directPort", 80)).contains("directPort"));
    }
}
