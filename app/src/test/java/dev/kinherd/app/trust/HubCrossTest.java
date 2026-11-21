// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.recipe.Recipe;

import org.json.JSONArray;
import org.junit.Test;

import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.Map;

/**
 * Cross-implementation vector: {@code hub-signed-recipe.json} was signed by the hub's own signer
 * ({@code cd server && go run ./cmd/kinherd sign -key ../tools/secrets/dev-publisher.key …}) with the dev publisher
 * key. It is pretty-printed, unsorted at the source, and holds non-ASCII text, U+2028, escapes, {@code 300.0},
 * {@code 1e21}, {@code 0.000001}, {@code 1e-7}, {@code -0.0} and a 20-digit integer, so a verification here proves
 * the node's canonical bytes equal the hub's (RFC 8785).
 */
public class HubCrossTest {
    static final String DEV_KEY_ID = "9f5f41fe560113f7", DEV_PUBLIC = "w2K7P2iEDPRSk15vmvGaP4vsqtpaXJ/7cWLUjeb/hNI=";

    static String resource(String name) throws Exception {
        try (InputStream in = HubCrossTest.class.getClassLoader().getResourceAsStream(name)) {
            return new String(in.readAllBytes(), StandardCharsets.UTF_8);
        }
    }

    static TrustedPublishers dev() throws Exception {
        return TrustedPublishers.parse(new JSONArray("[{\"keyId\":\"" + DEV_KEY_ID + "\",\"publicKey\":\"" + DEV_PUBLIC + "\"}]"));
    }

    @Test public void hubSignatureVerifiesOnTheNode() throws Exception {
        String text = resource("hub-signed-recipe.json");
        Map<String, Object> doc = CanonicalJson.parseObject(text);
        assertEquals(DEV_KEY_ID, dev().verify(doc));
        Recipe r = Recipe.parse(doc);
        assertEquals("xtest-canonical", r.id);
        assertEquals(DEV_KEY_ID, r.signedBy);
        String canon = new String(CanonicalJson.signedBytes(doc), StandardCharsets.UTF_8);
        assertTrue(canon, canon.contains("\"Zed\":1e+21") && canon.contains("\"memoryBudgetMB\":300") && canon.contains("\"neg\":0")
                && canon.contains("\"tiny\":1e-7") && canon.contains("\"small\":0.000001") && canon.contains("\"big\":12345678901234567000")
                && canon.contains(" ") && canon.contains("é😀"));
    }

    @Test public void tamperedHubRecipeFails() throws Exception {
        String text = resource("hub-signed-recipe.json");
        for (String[] t : new String[][]{{"\"version\": 7", "\"version\": 8"}, {"mtk-mdla_shim", "mtk-gpu_shim"}, {"\"<40\"", "\"<400\""}}) {
            assertTrue(t[0], text.contains(t[0]));
            try { dev().verify(CanonicalJson.parseObject(text.replace(t[0], t[1]))); fail(t[1]); }
            catch (TrustedPublishers.SignatureException e) { assertTrue(e.getMessage().contains("does not verify")); }
        }
    }
}
