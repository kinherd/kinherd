// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.trust.Ed25519;

import org.json.JSONObject;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

/** Ticket verification against the hub's fixed test vectors (docs/DIRECT.md §4) and the negative checks listed there. */
public class TicketVerifierTest {
    public static final byte[] SEED = hex("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f");
    public static final String PUB_B64 = "A6EHv/POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg=", KID = "56475aa75463474c";
    static final String V1_PAYLOAD = "{\"v\":1,\"kid\":\"56475aa75463474c\",\"sub\":\"7\",\"cn\":\"photo-app\",\"node\":\"pixel-7-pro\","
            + "\"model\":\"clip-l14-336\",\"ver\":\"1\",\"jti\":\"00112233445566778899aabbccddeeff\",\"iat\":1767225600,\"exp\":1767225660}";
    static final String V1 = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiNyIsImNuIjoicGhvdG8tYXBwIiwibm9kZSI6InBpeGVsLTctcHJvIiwibW9kZWwiOiJjbGlwLWwxNC0zMzYiLCJ2ZXIiOiIxIiwianRpIjoiMDAxMTIyMzM0NDU1NjY3Nzg4OTlhYWJiY2NkZGVlZmYiLCJpYXQiOjE3NjcyMjU2MDAsImV4cCI6MTc2NzIyNTY2MH0.7LjV10njCTTZzWgrbQskA_DOJgjDouwN7tTu2Ge-u7ymjl2VT5YS-6vk-BjQLg985kTwmYlbbsr_2lZpST4iAg";
    static final String V2 = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiNDIiLCJjbiI6ImhvbWUtYXNzaXN0YW50Iiwibm9kZSI6InR2IiwibW9kZWwiOiJlZmZpY2llbnRuZXQtbGl0ZTQiLCJ2ZXIiOiIyIiwianRpIjoiZmZlZWRkY2NiYmFhOTk4ODc3NjY1NTQ0MzMyMjExMDAiLCJpYXQiOjE3OTg3NjE2MDAsImV4cCI6MTc5ODc2MTY2MH0.GAvha6HZMP8twrsS1DA4gdfIkAr-1aOQcTsWdG19OlSVgogYDa0w2AoZM3oqM9z9IKVWEef7phYmha0q1J2fCA";

    final AtomicLong now = new AtomicLong(1767225600_000L);
    final AtomicReference<String> node = new AtomicReference<>("pixel-7-pro");
    final TicketVerifier v = verifier();

    TicketVerifier verifier() {
        TicketVerifier t = new TicketVerifier(now::get, node::get);
        t.setKeys(Map.of(KID, Base64.getDecoder().decode(PUB_B64)));
        return t;
    }

    static byte[] hex(String h) {
        byte[] b = new byte[h.length() / 2];
        for (int i = 0; i < b.length; i++) b[i] = (byte) Integer.parseInt(h.substring(2 * i, 2 * i + 2), 16);
        return b;
    }

    static String b64u(byte[] b) { return Base64.getUrlEncoder().withoutPadding().encodeToString(b); }

    /** A ticket signed with the vector key (the hub's ticket private key in these tests). */
    public static String sign(String payload) {
        byte[] p = payload.getBytes(StandardCharsets.UTF_8);
        return b64u(p) + "." + b64u(Ed25519.sign(SEED, p));
    }

    void rejected(String token, String model, String ver, String why) {
        try {
            v.verify(token, model, ver);
            fail("accepted, expected: " + why);
        } catch (TicketVerifier.Rejected e) {
            assertTrue(e.getMessage() + " should mention " + why, e.getMessage().contains(why));
        }
    }

    @Test public void vectorKeyMatchesTheDoc() {
        byte[] pk = Ed25519.publicKey(SEED);
        assertEquals(PUB_B64, Base64.getEncoder().encodeToString(pk));
        assertEquals(KID, Ed25519.keyId(pk));
        assertEquals(V1, sign(V1_PAYLOAD));   // Ed25519 is deterministic: our signer reproduces the hub's vector
    }

    @Test public void vector1Verifies() throws Exception {
        TicketVerifier.Ticket t = v.verify(V1, "clip-l14-336", "1");
        assertEquals("7", t.sub);
        assertEquals("photo-app", t.cn);
        assertEquals("00112233445566778899aabbccddeeff", t.jti);
        assertEquals(1767225660L, t.exp);
    }

    @Test public void vector2Verifies() throws Exception {
        node.set("tv");
        now.set(1798761600_000L + 59_000);
        TicketVerifier.Ticket t = v.verify(V2, "efficientnet-lite4", "2");
        assertEquals("42", t.sub);
        assertEquals("home-assistant", t.cn);
    }

    @Test public void skewWindow() throws Exception {
        now.set(1767225570_000L);                         // iat - 30: still fine
        verifier().verify(V1, "clip-l14-336", "1");
        now.set(1767225690_000L);                         // exp + 30: still fine
        verifier().verify(V1, "clip-l14-336", "1");
        now.set(1767225691_000L);                         // exp + 31
        rejected(V1, "clip-l14-336", "1", "expired");
        now.set(1767225569_000L);                         // iat - 31
        rejected(V1, "clip-l14-336", "1", "not valid yet");
    }

    @Test public void wrongModelNodeOrVersion() {
        rejected(V1, "efficientnet-lite4", null, "another model");
        rejected(V1, "clip-l14-336", "2", "another model version");
        node.set("tv");
        rejected(V1, "clip-l14-336", "1", "another node");
    }

    @Test public void replayIsRefusedUntilExpiry() throws Exception {
        v.verify(V1, "clip-l14-336", "1");
        rejected(V1, "clip-l14-336", "1", "already used");
        now.addAndGet(59_000);
        rejected(V1, "clip-l14-336", "1", "already used");
    }

    @Test public void aRejectedTicketDoesNotConsumeItsJti() throws Exception {
        rejected(V1, "efficientnet-lite4", null, "another model");
        v.verify(V1, "clip-l14-336", "1");                // still usable once
    }

    @Test public void badSignatures() {
        String[] parts = V1.split("\\.");
        byte[] sig = Base64.getUrlDecoder().decode(parts[1]);
        sig[10] ^= 0x01;
        rejected(parts[0] + "." + b64u(sig), "clip-l14-336", "1", "signature");
        String v2payload = V2.split("\\.")[0];
        rejected(v2payload + "." + parts[1], "efficientnet-lite4", "2", "signature"); // another ticket's payload
        // a payload changed after signing (same kid, another model)
        rejected(b64u(V1_PAYLOAD.replace("clip-l14-336", "yolo").getBytes(StandardCharsets.UTF_8)) + "." + parts[1], "yolo", null, "signature");
    }

    @Test public void unknownKeyAndMalformed() {
        TicketVerifier none = new TicketVerifier(now::get, node::get);
        try { none.verify(V1, "clip-l14-336", "1"); fail(); } catch (TicketVerifier.Rejected e) { assertTrue(e.getMessage().contains("unknown ticket key")); }
        for (String bad : new String[]{"", "abc", "a.b.c", ".x", "x.", "!!!.???", "e30.AAAA", "x".repeat(5000)})
            try { v.verify(bad, "clip-l14-336", null); fail(bad); } catch (TicketVerifier.Rejected expected) {}
        // a different key signing a well-formed ticket with the trusted kid
        byte[] other = new byte[32];
        byte[] p = V1_PAYLOAD.getBytes(StandardCharsets.UTF_8);
        rejected(b64u(p) + "." + b64u(Ed25519.sign(other, p)), "clip-l14-336", "1", "signature");
    }

    @Test public void lifetimeAndVersionField() {
        String longLived = V1_PAYLOAD.replace("1767225660", String.valueOf(1767225600L + 2 * 24 * 3600));
        rejected(sign(longLived), "clip-l14-336", "1", "lifetime");
        rejected(sign(V1_PAYLOAD.replace("\"v\":1", "\"v\":2")), "clip-l14-336", "1", "version");
        rejected(sign(V1_PAYLOAD.replace(",\"jti\":\"00112233445566778899aabbccddeeff\"", "")), "clip-l14-336", "1", "incomplete");
    }

    static String withJti(int i) { return sign(V1_PAYLOAD.replace("00112233445566778899aabbccddeeff", String.format("%032x", i))); }

    TicketVerifier small(int cap) {
        TicketVerifier t = new TicketVerifier(now::get, now::get, node::get, cap); // monotonic = wall: no clock steps
        t.setKeys(Map.of(KID, Base64.getDecoder().decode(PUB_B64)));
        return t;
    }

    @Test public void aFullCacheRefusesNewTicketsInsteadOfEvictingLiveOnes() throws Exception {
        TicketVerifier t = small(100);
        t.verify(V1, "clip-l14-336", "1");                // the jti an attacker wants to replay
        for (int i = 0; i < 99; i++) t.verify(withJti(i), "clip-l14-336", "1");
        assertEquals(100, t.seenCount());
        try { t.verify(withJti(500), "clip-l14-336", "1"); fail("cache full"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.capacity); }
        try { t.verify(V1, "clip-l14-336", "1"); fail("replay after a flood"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.getMessage().contains("already used")); assertTrue(!e.capacity); }
    }

    @Test public void expiredEntriesArePurged() throws Exception {
        TicketVerifier t = small(10);
        for (int i = 0; i < 10; i++) t.verify(withJti(i), "clip-l14-336", "1");
        now.set(1767225690_000L);                         // exp + 30: still remembered (the tickets would still pass)
        assertEquals(10, t.seenCount());
        now.set(1767225690_001L);
        assertEquals(0, t.seenCount());
        // and room again for fresh tickets
        String fresh = sign(V1_PAYLOAD.replace("1767225600", "1767225680").replace("1767225660", "1767225740"));
        t.verify(fresh, "clip-l14-336", "1");
        assertEquals(1, t.seenCount());
    }

    @Test public void lifetimeIsCappedAtSixtySeconds() throws Exception {
        rejected(sign(V1_PAYLOAD.replace("1767225660", "1767225661")), "clip-l14-336", "1", "lifetime");
        v.verify(sign(V1_PAYLOAD.replace("1767225660", "1767225630").replace("0011", "7711")), "clip-l14-336", "1");
    }

    @Test public void keysFromWelcomeAndRotation() throws Exception {
        JSONObject w = new JSONObject("{\"type\":\"welcome\",\"hub\":\"h\",\"tickets\":{\"keyId\":\"" + KID + "\",\"publicKey\":\"" + PUB_B64 + "\"},"
                + "\"ticketKeys\":[{\"keyId\":\"" + KID + "\",\"publicKey\":\"" + PUB_B64 + "\"},{\"keyId\":\"old\",\"publicKey\":\"" + PUB_B64 + "\"},"
                + "{\"keyId\":\"bad\",\"publicKey\":\"AAAA\"}]}");
        Map<String, byte[]> k = TicketVerifier.keysFromWelcome(w);
        assertEquals(2, k.size());
        assertTrue(k.containsKey("old"));
        assertNull(TicketVerifier.keysFromWelcome(new JSONObject("{\"type\":\"welcome\"}")));
        TicketVerifier t = new TicketVerifier(now::get, node::get);
        t.setKeys(k);
        t.verify(V1, "clip-l14-336", "1");
        t.setKeys(Map.of());                              // hub turned direct off / rotated the key away
        try { t.verify(sign(V1_PAYLOAD.replace("0011", "9911")), "clip-l14-336", "1"); fail(); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.getMessage().contains("unknown ticket key")); }
    }

    @Test public void multiUseTicketsCountTheirUses() throws Exception {
        String t = sign(V1_PAYLOAD.replace(",\"iat\"", ",\"uses\":3,\"iat\""));
        assertEquals(1, v.verify(t, "clip-l14-336", "1").seq);
        assertEquals(2, v.verify(t, "clip-l14-336", "1").seq);
        TicketVerifier.Ticket third = v.verify(t, "clip-l14-336", "1");
        assertEquals(3, third.seq);
        assertEquals(3, third.uses);
        rejected(t, "clip-l14-336", "1", "used up");
        assertEquals(1, v.seenCount());                   // one entry however many uses
        assertEquals(1, v.verify(withJti(7), "clip-l14-336", "1").seq); // a single-use ticket has seq 1
    }

    @Test public void usesAndMultiUseLifetimeAreBounded() {
        for (String u : new String[]{"0", "-1", "1.5", "\"3\"", String.valueOf(TicketVerifier.MAX_USES + 1)})
            rejected(sign(V1_PAYLOAD.replace(",\"iat\"", ",\"uses\":" + u + ",\"iat\"")), "clip-l14-336", "1", "uses");
        String tenMin = V1_PAYLOAD.replace("1767225660", String.valueOf(1767225600L + 600));
        rejected(sign(tenMin), "clip-l14-336", "1", "lifetime");                 // single-use: 60 s at most
        try { v.verify(sign(tenMin.replace(",\"iat\"", ",\"uses\":50,\"iat\"")), "clip-l14-336", "1"); }
        catch (TicketVerifier.Rejected e) { fail(e.getMessage()); }              // multi-use: up to 10 min
        rejected(sign(V1_PAYLOAD.replace("1767225660", String.valueOf(1767225600L + 601)).replace(",\"iat\"", ",\"uses\":50,\"iat\"")),
                "clip-l14-336", "1", "lifetime");
    }

    // F1 (as server/sealing/replay_clock_test.go): a step of the wall clock does not let a used ticket through again.
    // The wall clock jumps past the ticket's exp + 30 s, an unrelated verify purges, and the clock is corrected while
    // only seconds of real time have passed.
    @Test public void aWallClockStepDoesNotForgetAUsedTicket() throws Exception {
        for (long jump : new long[]{2 * 3_600_000L, 91_000L, 86_400_000L}) {
            now.set(1767225600_000L);
            AtomicLong real = new AtomicLong(0);
            TicketVerifier t = new TicketVerifier(now::get, real::get, node::get, 10);
            t.setKeys(Map.of(KID, Base64.getDecoder().decode(PUB_B64)));
            t.verify(V1, "clip-l14-336", "1");
            real.set(5_000);
            now.addAndGet(jump);
            assertEquals(1, t.seenCount());                 // the jump alone does not purge it
            real.set(10_000);
            now.set(1767225610_000L);                       // corrected: V1 would pass the expiry check again
            try { t.verify(V1, "clip-l14-336", "1"); fail("jump " + jump + ": a used ticket was accepted again"); }
            catch (TicketVerifier.Rejected e) { assertTrue(e.getMessage().contains("already used")); }
        }
    }

    // F1, the other way: real time is past the entry's lifetime, but the wall clock was set back, so the ticket could
    // pass the expiry check again: it stays remembered until both clocks are past exp + 30 s.
    @Test public void aClockSetBackKeepsAUsedTicket() throws Exception {
        now.set(1767225600_000L);
        AtomicLong real = new AtomicLong(0);
        TicketVerifier t = new TicketVerifier(now::get, real::get, node::get, 10);
        t.setKeys(Map.of(KID, Base64.getDecoder().decode(PUB_B64)));
        t.verify(V1, "clip-l14-336", "1");
        real.set(3_600_000);                                // an hour later in real time; the wall clock reads iat + 20 s
        now.set(1767225620_000L);
        try { t.verify(V1, "clip-l14-336", "1"); fail("replayed after the clock was set back"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.getMessage().contains("already used")); }
        now.set(1767225690_001L);                           // the wall clock is past exp + 30 s, the kept 70 s are not
        assertEquals(1, t.seenCount());
        real.set(3_600_000 + 70_001);                       // both clocks past it: forgotten
        assertEquals(0, t.seenCount());
    }
}
