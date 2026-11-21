// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.security.KeyFactory;
import java.security.PublicKey;
import java.security.Signature;
import java.security.spec.X509EncodedKeySpec;
import java.util.Base64;

/** The client's Ed25519 (BouncyCastle subset) against RFC 8032, the JDK's Ed25519, and the DIRECT.md receipt vector. */
public class ReceiptSigningTest {
    static byte[] hex(String h) {
        byte[] b = new byte[h.length() / 2];
        for (int i = 0; i < b.length; i++) b[i] = (byte) Integer.parseInt(h.substring(2 * i, 2 * i + 2), 16);
        return b;
    }

    @Test public void rfc8032Vectors() {
        byte[] k = hex("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60");
        assertArrayEquals(hex("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"), UseReceipts.publicKey(k));
        assertArrayEquals(hex("e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"),
                UseReceipts.sign(k, new byte[0]));
        byte[] k2 = hex("4ccd089b28ff96da9db6c346ec114e0f5b8a319f35aba624da8cf6ed4fb8a6fb");
        assertArrayEquals(hex("92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00"),
                UseReceipts.sign(k2, new byte[]{0x72}));
    }

    @Test public void agreesWithTheJdk() throws Exception {
        java.util.Random rnd = new java.util.Random(7);
        for (int i = 0; i < 20; i++) {
            byte[] seed = new byte[32], msg = new byte[rnd.nextInt(300)];
            rnd.nextBytes(seed);
            rnd.nextBytes(msg);
            byte[] k = seed, pub = UseReceipts.publicKey(seed);
            byte[] spki = new byte[44];
            System.arraycopy(hex("302a300506032b6570032100"), 0, spki, 0, 12);
            System.arraycopy(pub, 0, spki, 12, 32);
            PublicKey pk = KeyFactory.getInstance("Ed25519").generatePublic(new X509EncodedKeySpec(spki));
            Signature v = Signature.getInstance("Ed25519");
            v.initVerify(pk);
            v.update(msg);
            assertTrue(v.verify(UseReceipts.sign(k, msg)));
        }
    }

    /**
     * Byte-identical to the hand-written signer this replaced (commit 7e8d2f5): the first three signatures of the
     * seeded vectors above, and SHA-256 over (publicKey ‖ signature) of all twenty, as that signer produced them.
     */
    @Test public void identicalToThePreviousSigner() throws Exception {
        String[] first = {
            "325393eb8e023a741da77ce025ea9d3557dfe471403ba68667993a2e9f0c2c2775c78f033c3857f16f10565377740850388f558ff73eebe4a22d6ba5f9837106",
            "01620fcaa4c44a55a71c202ac7ab3a26f50fd179f5dad0c7d598c742602715568e120b0558f1d763d6591a444be2a2deb022b88b1576920f92dcca41dc38e708",
            "3558cc565de03449d29dcc67323f1fc645c2cfbef3c9365917bf211fe5616d69b32c2ca43ec1a2781ddc5aa44e210b9bc8a115ab88f9eae4fb174e3e5969dd0d",
        };
        java.util.Random rnd = new java.util.Random(7);
        java.security.MessageDigest md = java.security.MessageDigest.getInstance("SHA-256");
        for (int i = 0; i < 20; i++) {
            byte[] seed = new byte[32], msg = new byte[rnd.nextInt(300)];
            rnd.nextBytes(seed);
            rnd.nextBytes(msg);
            byte[] sig = UseReceipts.sign(seed, msg);
            if (i < first.length) assertArrayEquals(hex(first[i]), sig);
            md.update(UseReceipts.publicKey(seed));
            md.update(sig);
        }
        assertArrayEquals(hex("f6ff26bb7eb67aaec248a804d97925cf8c1ad957652703647066b2672b7ac2ac"), md.digest());
    }

    @Test public void directMdReceiptVector() {
        UseReceipts.Signer s = new UseReceipts.Signer(hex("202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"),
                "0123456789abcdef0123456789abcdef");
        assertEquals("Kay64UG8yvCyLhqU000LxzYeUm0L/hLIl5S8kyKWbdc=", Base64.getEncoder().encodeToString(s.publicKey()));
        assertEquals("1.4VfiqOYEaknkKBZJkN5NcglGT5Of61SVvkbdtSyGXn_zRk0_cJdtCaDrNTDGwg2tDhQdnmV1tECxMuOyBlCzAw",
                s.receipt(1, "hello".getBytes(StandardCharsets.UTF_8)));
    }
}
