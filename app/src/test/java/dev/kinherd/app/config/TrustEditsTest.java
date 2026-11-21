// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.trust.Ed25519;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONObject;
import org.junit.Test;

import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.time.Instant;

/** gateway.conf after the hub's trust frame (the shared vector: A → A+B → B). */
public class TrustEditsTest {
    static final String TOKEN = "sk-aigw-" + "t".repeat(32);
    static final long NOW = Instant.parse("2026-11-19T12:00:00Z").toEpochMilli();

    static String vector() throws Exception {
        try (InputStream in = TrustEditsTest.class.getClassLoader().getResourceAsStream("trust-update-vector.json")) {
            return new String(in.readAllBytes(), StandardCharsets.UTF_8);
        }
    }

    @Test public void frameRotatesTrustedPublishers() throws Exception {
        String conf = "{\"role\":\"node\",\"name\":\"tv\",\"queueSize\":3,\"listen\":false,"
                + "\"hub\":{\"url\":\"wss://hub.example/v1/nodes/connect\",\"transport\":\"websocket\"},\"trustedPublishers\":[" + TestKeys.configEntry() + "]}";
        JSONObject v = new JSONObject(vector());
        String frame = new JSONObject().put("type", "trust").put("updates", v.getJSONArray("updates")).toString();

        TrustEdits.Result r = TrustEdits.apply(conf, frame, NOW, TOKEN, "x");
        assertTrue(String.join("\n", r.log), r.text != null && r.log.size() == 2 && r.log.get(1).startsWith("publisher trust updated to serial 2"));
        JSONObject o = new JSONObject(r.text);
        assertEquals(1, o.getJSONArray("trustedPublishers").length());
        assertEquals(Ed25519.keyId(TestKeys.OTHER_PUBLIC), o.getJSONArray("trustedPublishers").getJSONObject(0).getString("keyId"));
        assertEquals(2, o.getJSONObject("_trust").getLong("serial"));
        assertEquals(3, o.getInt("queueSize")); // other keys kept
        GatewayConfig cfg = GatewayConfig.parse(r.text, "x", TOKEN, null);
        assertEquals(java.util.List.of(Ed25519.keyId(TestKeys.OTHER_PUBLIC)), cfg.trustedPublishers.keyIds());
        assertTrue(cfg.warnings.toString(), cfg.warnings.stream().noneMatch(w -> w.contains("_trust")));

        // the same frame again (e.g. after the reload's new welcome) changes nothing
        TrustEdits.Result again = TrustEdits.apply(r.text, frame, NOW, TOKEN, "x");
        assertNull(again.text);
        assertTrue(again.log.isEmpty());

        // only update 2: refused, logged, config untouched
        String only2 = new JSONObject().put("type", "trust").put("updates", new org.json.JSONArray().put(v.getJSONArray("updates").get(1))).toString();
        TrustEdits.Result refused = TrustEdits.apply(conf, only2, NOW, TOKEN, "x");
        assertNull(refused.text);
        assertTrue(refused.log.toString(), refused.log.get(0).contains("refused (untrusted)"));
    }
}
