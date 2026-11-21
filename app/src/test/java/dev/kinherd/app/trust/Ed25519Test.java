// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.json.JSONArray;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.Map;

/**
 * Ed25519 against RFC 8032 §7.1 test vectors (on the packaged BouncyCastle subset), keyIds, and document
 * verification with trusted publishers: good, tampered, unknown key, unsigned.
 */
public class Ed25519Test {
    static byte[] hex(String h) {
        byte[] b = new byte[h.length() / 2];
        for (int i = 0; i < b.length; i++) b[i] = (byte) Integer.parseInt(h.substring(2 * i, 2 * i + 2), 16);
        return b;
    }

    // RFC 8032 7.1 TEST 1 and TEST 2
    static final byte[] SK1 = hex("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"),
            PK1 = hex("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"),
            SIG1 = hex("e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"),
            SK2 = hex("4ccd089b28ff96da9db6c346ec114e0f5b8a319f35aba624da8cf6ed4fb8a6fb"),
            PK2 = hex("3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c"),
            SIG2 = hex("92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00");

    @Test public void rfc8032Vectors() {
        assertArrayEquals(PK1, Ed25519.publicKey(SK1));
        assertArrayEquals(SIG1, Ed25519.sign(SK1, new byte[0]));
        assertTrue(Ed25519.verify(PK1, new byte[0], SIG1));
        assertArrayEquals(PK2, Ed25519.publicKey(SK2));
        assertArrayEquals(SIG2, Ed25519.sign(SK2, new byte[]{0x72}));
        assertTrue(Ed25519.verify(PK2, new byte[]{0x72}, SIG2));
    }

    @Test public void tamperedOrMalformedFails() {
        byte[] bad = SIG2.clone();
        bad[10] ^= 1;
        assertFalse(Ed25519.verify(PK2, new byte[]{0x72}, bad));
        assertFalse(Ed25519.verify(PK2, new byte[]{0x73}, SIG2));
        assertFalse(Ed25519.verify(PK1, new byte[]{0x72}, SIG2));
        assertFalse(Ed25519.verify(new byte[31], new byte[0], SIG1));
        assertFalse(Ed25519.verify(PK1, new byte[0], new byte[63]));
    }

    @Test public void keyIdIsFirst16HexOfSha256() throws Exception {
        String full = dev.kinherd.app.model.Hashing.sha256Hex(PK1);
        assertEquals(full.substring(0, 16), Ed25519.keyId(PK1));
    }

    static final String RECIPE = "{\"schema\":1,\"id\":\"tv\",\"version\":3,\"title\":\"TV\",\"models\":[{\"id\":\"m\",\"version\":\"1\"}],\"budget\":1.0}";

    @Test public void signedDocumentVerifies() throws Exception {
        Map<String, Object> doc = CanonicalJson.parseObject(TestKeys.sign(RECIPE));
        assertEquals(Ed25519.keyId(TestKeys.PUBLIC), TestKeys.trusted().verify(doc));
        // re-serialised differently (key order, whitespace, 1.0 vs 1): still the same canonical bytes
        String reordered = "{ \"budget\": 1, \"title\":\"TV\", \"signature\": " + CanonicalJson.write(doc.get("signature"))
                + ", \"version\":3, \"id\":\"tv\", \"schema\":1, \"models\":[{\"version\":\"1\",\"id\":\"m\"}] }";
        TestKeys.trusted().verify(CanonicalJson.parseObject(reordered));
    }

    @Test public void tamperedDocumentIsRefused() throws Exception {
        String signed = TestKeys.sign(RECIPE);
        expectRefused(signed.replace("\"version\":3", "\"version\":4"), "does not verify");
        expectRefused(signed.replace("\"id\":\"m\"", "\"id\":\"evil\""), "does not verify");
        expectRefused(RECIPE, "not signed");
        expectRefused(TestKeys.sign(CanonicalJson.parseObject(RECIPE), TestKeys.OTHER_SEED), "untrusted key");
    }

    private static void expectRefused(String json, String why) throws Exception {
        try { TestKeys.trusted().verify(CanonicalJson.parseObject(json)); fail("accepted"); }
        catch (TrustedPublishers.SignatureException e) { assertTrue(e.getMessage(), e.getMessage().contains(why)); }
    }

    @Test public void configListChecksKeyIds() throws Exception {
        TrustedPublishers t = TrustedPublishers.parse(new JSONArray("[" + TestKeys.configEntry() + "]"));
        assertEquals(1, t.size());
        try { TrustedPublishers.parse(new JSONArray("[{\"keyId\":\"0000000000000000\",\"publicKey\":\"" + java.util.Base64.getEncoder().encodeToString(TestKeys.PUBLIC) + "\"}]")); fail(); }
        catch (IllegalArgumentException e) { assertTrue(e.getMessage().contains("does not match")); }
        try { TrustedPublishers.parse(new JSONArray("[{\"publicKey\":\"abc\"}]")); fail(); }
        catch (IllegalArgumentException e) { assertTrue(e.getMessage().contains("32-byte")); }
        assertEquals("tv", new String(new byte[]{'t', 'v'}, StandardCharsets.UTF_8));
    }
}
