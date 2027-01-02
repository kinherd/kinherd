// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.pair;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.config.ConfigEdits;
import dev.kinherd.app.config.ConfigException;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Test;

import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import mockwebserver3.RecordedRequest;
import okhttp3.OkHttpClient;

/** Pairing payloads, the pair request / response against a fake hub, the token vault and the config it writes. */
public class PairingTest {
    static final String TOKEN = "node-token-".repeat(4);
    final MockWebServer hub = new MockWebServer();

    @Before public void setUp() throws Exception { hub.start(); }
    @After public void tearDown() throws Exception { hub.close(); }

    @Test public void payloads() {
        PairingPayload p = PairingPayload.parse("{\"v\":1,\"hub\":\"https://hub.example.com/\",\"code\":\"abcd-2345\"}");
        assertEquals("https://hub.example.com", p.hub);
        assertEquals("ABCD2345", p.code);
        assertFalse(p.toString().contains("ABCD2345"));
        assertEquals("https://hub.lan:8443", PairingPayload.fromInput("hub.lan:8443", "abcd 2345").hub);
        assertEquals("ABCD2345", PairingPayload.fromInput("ignored", "{\"v\":1,\"hub\":\"https://x.y\",\"code\":\"ABCD2345\"}").code);
        for (String bad : new String[]{"{\"v\":2,\"hub\":\"https://x\",\"code\":\"ABCD2345\"}", "{\"v\":1,\"hub\":\"http://x\",\"code\":\"ABCD2345\"}",
                "{\"v\":1,\"hub\":\"https://x\",\"code\":\"A!\"}", "not json", "{\"v\":1,\"hub\":\"https://x?a=1\",\"code\":\"ABCD2345\"}"})
            try { PairingPayload.parse(bad); fail(bad); } catch (IllegalArgumentException expected) {}
    }

    PairingPayload payload() { return PairingPayload.of(hub.url("/").toString().replace("http://", "https://"), "ABCD2345"); }

    /** MockWebServer speaks plain HTTP; the client's URL is rewritten from https for the test only. */
    OkHttpClient http() {
        return new OkHttpClient.Builder().addInterceptor(ch -> ch.proceed(ch.request().newBuilder()
                .url(ch.request().url().newBuilder().scheme("http").build()).build())).build();
    }

    @Test public void pairRequestAndResponse() throws Exception {
        hub.enqueue(new MockResponse.Builder().code(200).body("{\"nodeToken\":\"" + TOKEN + "\",\"hubName\":\"home-hub\",\"wsUrl\":\"wss://hub.example.com/v1/nodes/connect\"}").build());
        PairingClient.Result r = new PairingClient(http()).pair(payload(), "tv", new JSONObject().put("model", "Smart TV").put("abi", new JSONArray().put("armeabi-v7a")));
        assertEquals(TOKEN, r.nodeToken);
        assertEquals("home-hub", r.hubName);
        assertEquals("wss://hub.example.com/v1/nodes/connect", r.wsUrl);
        assertFalse(r.toString().contains(TOKEN));
        RecordedRequest req = hub.takeRequest();
        assertEquals("POST", req.getMethod());
        assertEquals("/v1/nodes/pair", req.getUrl().encodedPath());
        assertNull(req.getHeaders().get("Authorization"));
        JSONObject body = new JSONObject(req.getBody().utf8());
        assertEquals("ABCD2345", body.getString("code"));
        assertEquals("tv", body.getString("name"));
        assertEquals("Smart TV", body.getJSONObject("device").getString("model"));
    }

    /**
     * An account pairing code from a hosted cell, exactly as the hub's qrPayload writes it: the public https base,
     * publisher keyIds and no certificate pin. Parsed as the app's "Scan QR code" does, checked against a fresh
     * (unpinned) node, redeemed at {hub}/v1/nodes/pair, and the answer's wsUrl accepted.
     */
    @Test public void hostedCellAccountQr() throws Exception {
        String qr = "{\"v\":1,\"hub\":\"https://c1.example.com\",\"code\":\"K7TQ3MZA\",\"publishers\":[\"0123456789abcdef\"]}";
        PairingPayload p = PairingPayload.fromInput("", qr);
        assertEquals("https://c1.example.com", p.hub);
        assertEquals("K7TQ3MZA", p.code);
        assertEquals(java.util.List.of("0123456789abcdef"), p.publishers);
        assertNull(p.hubCertSha256);                                  // system trust for the public address
        assertFalse(p.deviceFlow() || p.discovered);
        HubPin.checkRepoint(null, p.hub, p.hubCertSha256);            // a node not yet paired takes any hub
        assertNull(HubPin.certFor(null, p.hubCertSha256));

        hub.enqueue(new MockResponse.Builder().code(201).body("{\"nodeToken\":\"" + TOKEN + "\",\"name\":\"alice.Pixel-8\",\"hubName\":\"cell\","
                + "\"wsUrl\":\"wss://c1.example.com/v1/nodes/connect\",\"hub\":\"https://c1.example.com\",\"pending\":false,"
                + "\"publishers\":[{\"keyId\":\"0123456789abcdef\",\"publicKey\":\"x\"}]}").build());
        okhttp3.HttpUrl mock = hub.url("/");
        java.util.concurrent.atomic.AtomicReference<String> asked = new java.util.concurrent.atomic.AtomicReference<>();
        OkHttpClient toMock = new OkHttpClient.Builder().addInterceptor(ch -> { asked.set(ch.request().url().toString()); return ch.proceed(ch.request().newBuilder()
                .url(ch.request().url().newBuilder().scheme("http").host(mock.host()).port(mock.port()).build()).build()); }).build();
        PairingClient.Result r = new PairingClient(toMock).pair(p, "Pixel 8", new JSONObject().put("model", "Pixel 8"));
        assertEquals("wss://c1.example.com/v1/nodes/connect", r.wsUrl);
        assertFalse(r.pending);
        HubPin.checkAnswer(null, p.hub, r.wsUrl);                     // same origin as the scanned hub
        RecordedRequest req = hub.takeRequest();
        assertEquals("/v1/nodes/pair", req.getUrl().encodedPath());
        assertEquals("https://c1.example.com/v1/nodes/pair", asked.get());  // the request goes to the scanned hub
        assertEquals("K7TQ3MZA", new JSONObject(req.getBody().utf8()).getString("code"));
    }

    @Test public void missingWsUrlIsDerivedAndErrorsAreReadable() throws Exception {
        hub.enqueue(new MockResponse.Builder().code(200).body("{\"nodeToken\":\"" + TOKEN + "\",\"hubName\":\"h\"}").build());
        PairingClient.Result r = new PairingClient(http()).pair(payload(), "tv", null);
        assertTrue(r.wsUrl, r.wsUrl.startsWith("wss://") && r.wsUrl.endsWith("/v1/nodes/connect"));
        hub.enqueue(new MockResponse.Builder().code(410).body("{\"error\":{\"code\":\"expired\",\"message\":\"code expired\"}}").build());
        try { new PairingClient(http()).pair(payload(), "tv", null); fail(); }
        catch (PairingClient.PairingException e) { assertEquals(410, e.httpStatus); assertTrue(e.getMessage().contains("expired")); }
        hub.enqueue(new MockResponse.Builder().code(200).body("{\"hubName\":\"h\"}").build());
        try { new PairingClient(http()).pair(payload(), "tv", null); fail(); }
        catch (PairingClient.PairingException e) { assertTrue(e.getMessage().contains("nodeToken")); }
    }

    @Test public void vaultAndPairedConfig() throws Exception {
        TokenVault v = new TokenVault.Memory();
        assertNull(v.get());
        v.put(TOKEN, null);
        assertEquals(TOKEN, v.get());
        String existing = "{\"name\":\"living-room-tv\",\"queueSize\":2,\"hub\":{\"url\":\"wss://old.example\",\"token\":\"" + "o".repeat(40) + "\",\"certSha256\":\"" + "a".repeat(64) + "\"}}";
        ConfigEdits.Edit e = ConfigEdits.paired(existing, "wss://hub.example.com/v1/nodes/connect", null, "home-hub",
                new JSONArray("[" + TestKeys.configEntry() + "]"), true, v.get(), "TV");
        JSONObject o = new JSONObject(e.text);
        assertEquals("node", o.getString("role"));
        assertEquals(2, o.getInt("queueSize"));                     // other keys kept
        assertFalse(o.getJSONObject("hub").has("token"));            // the token lives in the vault, not in gateway.conf
        assertFalse(o.getJSONObject("hub").has("certSha256"));       // the old hub's pin does not apply to the new hub
        assertTrue(o.getBoolean("autoApplyRecipes"));
        GatewayConfig c = GatewayConfig.parse(e.text, "TV", v.get(), null);
        assertTrue(c.pairedToken);
        assertEquals(TOKEN, c.hubLink.token);
        assertEquals("living-room-tv", c.name);
        assertEquals(1, c.trustedPublishers.size());
        try { GatewayConfig.parse(e.text, "TV", null, null); fail("no token anywhere"); }
        catch (ConfigException x) { assertTrue(x.getMessage().contains("pair")); }
        v.clear();
        assertNull(v.get());
    }

    @Test public void recipeConfigMergeKeepsHubAndToken() throws Exception {
        String conf = ConfigEdits.paired("", "wss://hub.example.com/v1/nodes/connect", null, "h", null, false, TOKEN, "TV").text;
        ConfigEdits.Edit e = ConfigEdits.mergeRecipe(conf, new JSONObject("{\"memoryBudgetMB\":800,\"keepAwake\":true,\"hub\":{\"url\":\"wss://evil\"},\"role\":\"hub\"}"), TOKEN, "TV");
        JSONObject o = new JSONObject(e.text);
        assertEquals(800, o.getInt("memoryBudgetMB"));
        assertEquals("wss://hub.example.com/v1/nodes/connect", o.getJSONObject("hub").getString("url"));
        assertEquals("node", o.getString("role"));
        assertEquals(java.util.Set.of("hub", "role"), new java.util.HashSet<>(e.ignored));
        try { ConfigEdits.mergeRecipe(conf, new JSONObject("{\"memoryBudgetMB\":5}"), TOKEN, "TV"); fail(); }
        catch (ConfigException x) { assertTrue(x.getMessage().contains("memoryBudgetMB")); }
    }
}
