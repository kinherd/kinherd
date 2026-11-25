// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sealing;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.file.Files;
import java.util.concurrent.atomic.AtomicLong;

/** Per-buyer keys (docs/E2E.md §3), the software secret path (the Keystore one needs a device). */
public class BuyerKeysTest {
    static final String A = "aaaaaaaaaaaaaaaaaaaaaaaaaa", B = "bbbbbbbbbbbbbbbbbbbbbbbbbb";
    final AtomicLong clock = new AtomicLong(1_798_761_600);

    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    static byte[] seed() {
        byte[] s = new byte[32];
        for (int i = 0; i < 32; i++) s[i] = (byte) (0x60 + i);
        return s;
    }

    /** The derivations match the Go reference (server/sealing/buyer_test.go TestPerBuyerVector). */
    @Test public void derivationsMatchTheReference() throws Exception {
        assertEquals("6f7eb76a2e2c3286b5bbebfe32a1bf20cb6bcd44d9cd60aabb6ff53df6e47a03",
                Sealing.hex(BuyerKeys.deviceSeed(BuyerKeys.software(seed()), A)));
        assertEquals("ec327b6d9441be8dc61a60014aff0f9ecfd1dc8261869499eb143901c51ea27a", Sealing.hex(BuyerKeys.jobSeed(seed(), A, 3)));
        assertEquals(466143L, BuyerKeys.phase(seed(), A));
        assertEquals(264021L, BuyerKeys.phase(seed(), B));
    }

    /** Each buyer has its own phase: two buyers' iat and exp differ, within one period before the process start. */
    @Test public void phasesDifferPerBuyer() throws Exception {
        long start = clock.get();
        BuyerKeys k = new BuyerKeys(BuyerKeys.software(seed()), clock::get, 0);
        Sealing.JobKey a = Sealing.JobKey.parse(k.bundle(A)), b = Sealing.JobKey.parse(k.bundle(B));
        assertFalse(a.iat == b.iat);
        assertFalse(a.exp == b.exp);
        for (Sealing.JobKey x : new Sealing.JobKey[]{a, b}) {
            assertTrue(x.iat <= start && x.iat > start - BuyerKeys.PERIOD);
            assertEquals(BuyerKeys.LIFETIME, x.exp - x.iat);
            x.validate(start);
        }
    }

    @Test public void buyersGetDistinctV2BundlesAndPinsSurvive() throws Exception {
        BuyerKeys k = new BuyerKeys(BuyerKeys.software(seed()), clock::get, 0);
        Sealing.JobKey a = Sealing.JobKey.parse(k.bundle(A)), b = Sealing.JobKey.parse(k.bundle(B));
        assertEquals(2, a.v);
        a.validate(clock.get());
        b.validate(clock.get());
        assertFalse(a.kid.equals(b.kid));
        assertFalse(a.fingerprint().equals(b.fingerprint()));
        assertFalse(a.fingerprint().equals(Sealing.hex(Sealing.sha256(Sealing.ed25519Signer(seed()).publicKey())))); // not the node's own key
        a.verifyBuyerProof("cell", "bm9uY2U=", A, k.proof("cell", "bm9uY2U=", A, a.kid));
        // a new process: the same device key for the buyer (its pin holds), a new job key
        BuyerKeys k2 = new BuyerKeys(BuyerKeys.software(seed()), clock::get, 0);
        Sealing.JobKey a2 = Sealing.JobKey.parse(k2.bundle(A));
        assertEquals(a.fingerprint(), a2.fingerprint());
        assertFalse(a.kid.equals(a2.kid));
    }

    @Test public void ringsOpenOnlyTheirBuyersKeysAndRotate() throws Exception {
        BuyerKeys k = new BuyerKeys(BuyerKeys.software(seed()), clock::get, 0);
        Sealing.JobKey a0 = Sealing.JobKey.parse(k.bundle(A));
        assertNotNull(k.ring(A).jobPrivate(a0.kid));
        assertNull(k.ring(B).jobPrivate(a0.kid));
        assertNull(k.ring("Not-A-Pseudonym").jobPrivate(a0.kid));
        clock.set(a0.iat + BuyerKeys.PERIOD + 3600);
        Sealing.JobKey a1 = Sealing.JobKey.parse(k.bundle(A));
        assertFalse(a0.kid.equals(a1.kid));
        assertEquals(a0.iat + BuyerKeys.PERIOD, a1.iat);
        assertNotNull(k.ring(A).jobPrivate(a0.kid)); // the previous period's key for its last day
        clock.set(a0.exp);
        assertNull(k.ring(A).jobPrivate(a0.kid));
        assertNotNull(k.ring(A).jobPrivate(a1.kid));
    }

    @Test public void cacheIsBounded() throws Exception {
        BuyerKeys k = new BuyerKeys(BuyerKeys.software(seed()), clock::get, 2);
        String first = k.bundle(A).getString("kid");
        k.bundle(B);
        k.bundle("cccccccccccccccccccccccccc");
        assertEquals(2, k.cached());
        assertEquals(first, k.bundle(A).getString("kid")); // evicted and derived again: the same key
    }

    @Test public void answerFrames() throws Exception {
        BuyerKeys k = new BuyerKeys(BuyerKeys.software(seed()), clock::get, 0);
        JSONObject a = new JSONObject(k.answer("cell", A, "bm9uY2U="));
        assertEquals("buyerJobKey", a.getString("type"));
        assertEquals(A, a.getString("buyer"));
        assertEquals("bm9uY2U=", a.getString("nonce"));
        Sealing.JobKey jk = Sealing.JobKey.parse(a.getJSONObject("jobKey"));
        jk.verifyBuyerProof("cell", "bm9uY2U=", A, a.getString("sig"));
        JSONObject bad = new JSONObject(k.answer("cell", "UPPER-case", "bm9uY2U="));
        assertTrue(bad.has("error"));
        assertFalse(bad.has("jobKey"));
        assertTrue(new JSONObject(k.answer("cell", A, "")).has("error"));
    }

    /** The software device key's seed is the secret (as on node-linux); on the JVM the Keystore path yields none. */
    @Test public void buyerSecretFollowsTheDeviceKey() throws Exception {
        File dir = tmp.newFolder();
        assertNull(DeviceKeys.buyerSecret(dir, null));
        assertNull(DeviceKeys.buyerSecret(dir, Sealing.ed25519Signer(seed()))); // no seed file: none
        Files.write(new File(dir, "sealing-device.key").toPath(), seed());
        Sealing.DeviceSigner dev = DeviceKeys.load(dir);
        BuyerKeys.Secret s = DeviceKeys.buyerSecret(dir, dev);
        assertNotNull(s);
        assertEquals("6f7eb76a2e2c3286b5bbebfe32a1bf20cb6bcd44d9cd60aabb6ff53df6e47a03", Sealing.hex(BuyerKeys.deviceSeed(s, A)));
        Sealing.DeviceSigner es256 = new Sealing.DeviceSigner() {
            public String alg() { return "es256"; }
            public byte[] publicKey() { return new byte[0]; }
            public byte[] sign(byte[] msg) { return new byte[0]; }
        };
        assertNull(DeviceKeys.buyerSecret(dir, es256)); // no AndroidKeyStore on the JVM: per-buyer keys off
    }
}
