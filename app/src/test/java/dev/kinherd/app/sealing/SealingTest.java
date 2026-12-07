// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sealing;

import static dev.kinherd.app.sealing.Sealing.hex;
import static dev.kinherd.app.sealing.Sealing.unhex;
import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.fail;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.InputStream;
import java.nio.charset.StandardCharsets;

/** The shared vectors (server/sealing/testdata/vectors.json, docs/E2E.md §9). */
public class SealingTest {
    static JSONObject vectors() throws Exception {
        try (InputStream in = SealingTest.class.getResourceAsStream("/sealing_vectors.json")) {
            return new JSONObject(new String(in.readAllBytes(), StandardCharsets.UTF_8));
        }
    }

    interface Body { void run() throws Exception; }

    static void fails(String code, Body b) throws Exception {
        try {
            b.run();
            fail("expected " + code);
        } catch (Sealing.SealingException e) {
            assertEquals(code, e.code);
        }
    }

    static Sealing.KeyRing ring(byte[] sk) {
        return kid -> kid.equals(Sealing.keyId(Sealing.x25519Public(sk))) ? sk : null;
    }

    @Test public void rfc9180() throws Exception {
        JSONObject r = vectors().getJSONObject("rfc9180");
        byte[] skE = Sealing.deriveKeyPair(unhex(r.getString("ikmE"))), skR = Sealing.deriveKeyPair(unhex(r.getString("ikmR")));
        assertEquals(r.getString("skEm"), hex(skE));
        assertEquals(r.getString("skRm"), hex(skR));
        assertEquals(r.getString("pkRm"), hex(Sealing.x25519Public(skR)));
        byte[] info = unhex(r.getString("info"));
        Object[] s = Sealing.setupS(unhex(r.getString("pkRm")), info, skE);
        assertEquals(r.getString("enc"), hex((byte[]) s[0]));
        Sealing.Context snd = (Sealing.Context) s[1];
        assertEquals(r.getString("key"), hex(snd.key));
        assertEquals(r.getString("baseNonce"), hex(snd.baseNonce));
        Sealing.Context rcv = Sealing.setupR((byte[]) s[0], skR, info);
        JSONArray encs = r.getJSONArray("encryptions");
        for (int i = 0; i < encs.length(); i++) {
            JSONObject e = encs.getJSONObject(i);
            assertEquals(e.getString("ct"), hex(snd.seal(unhex(e.getString("aad")), unhex(e.getString("pt")))));
            assertArrayEquals(unhex(e.getString("pt")), rcv.open(unhex(e.getString("aad")), unhex(e.getString("ct"))));
        }
    }

    @Test public void requestAndResponseVectors() throws Exception {
        JSONObject v = vectors(), jk = v.getJSONObject("jobKey"), q = v.getJSONObject("request"), a = v.getJSONObject("response");
        Sealing.Binding b = new Sealing.Binding(q.getString("node"), q.getString("model"), q.getString("jti"));
        Sealing.Sealed s = Sealing.sealRequest(unhex(jk.getString("jobPub")), b, q.getString("contentType"), unhex(q.getString("body")),
                q.getLong("iat"), unhex(q.getString("ephemeralSk")), unhex(q.getString("responseSk")));
        assertEquals(q.getString("envelope"), hex(s.envelope));
        assertEquals(jk.getString("kid"), Sealing.parseHeader(s.envelope).kid);
        Sealing.Request r = Sealing.openRequest(ring(unhex(jk.getString("jobSk"))), b, s.envelope);
        assertEquals(q.getString("contentType"), r.contentType);
        assertEquals(q.getLong("iat"), r.issuedAt);
        assertArrayEquals(unhex(q.getString("body")), r.body);
        byte[] renv = r.sealResponse(a.getString("contentType"), unhex(a.getString("body")), unhex(a.getString("ephemeralSk")));
        assertEquals(a.getString("envelope"), hex(renv));
        Sealing.Opened o = s.pending.openResponse(renv);
        assertEquals("application/json", o.contentType);
        assertArrayEquals(unhex(a.getString("body")), o.body);

        JSONObject d = v.getJSONObject("directRequest");
        Sealing.Binding db = new Sealing.Binding(d.getString("node"), d.getString("model"), d.getString("jti"));
        Sealing.Sealed ds = Sealing.sealRequest(unhex(jk.getString("jobPub")), db, d.getString("contentType"), unhex(d.getString("body")),
                d.getLong("iat"), unhex(d.getString("ephemeralSk")), unhex(d.getString("responseSk")));
        assertEquals(d.getString("envelope"), hex(ds.envelope));
        fails("sealed_invalid", () -> Sealing.openRequest(ring(unhex(jk.getString("jobSk"))), new Sealing.Binding(db.node, db.model, ""), ds.envelope));
    }

    @Test public void bindingTamperAndKeys() throws Exception {
        JSONObject v = vectors(), jk = v.getJSONObject("jobKey"), q = v.getJSONObject("request");
        byte[] env = unhex(q.getString("envelope")), sk = unhex(jk.getString("jobSk"));
        Sealing.Binding b = new Sealing.Binding(q.getString("node"), q.getString("model"), "");
        for (Sealing.Binding bad : new Sealing.Binding[]{new Sealing.Binding("tv", b.model, ""), new Sealing.Binding(b.node, "x", ""),
                new Sealing.Binding(b.node, b.model, "j")})
            fails("sealed_invalid", () -> Sealing.openRequest(ring(sk), bad, env));
        for (int i : new int[]{0, 4, 5, 20, 60, env.length - 1}) {
            byte[] e = env.clone();
            e[i] ^= 1;
            try { Sealing.openRequest(ring(sk), b, e); fail("flipped byte " + i + " opened"); } catch (Sealing.SealingException expected) { }
        }
        fails("job_key_unknown", () -> Sealing.openRequest(ring(Sealing.newX25519Key()), b, env));
        // another request's state does not open this answer
        Sealing.Sealed other = Sealing.sealRequest(unhex(jk.getString("jobPub")), b, "image/jpeg", new byte[]{1}, 0);
        fails("sealed_invalid", () -> other.pending.openResponse(unhex(v.getJSONObject("response").getString("envelope"))));
        // round trip with random keys + replay guard
        long now = 1798761600;
        Sealing.Sealed s = Sealing.sealRequest(Sealing.x25519Public(sk), b, "text/plain", "hi".getBytes(StandardCharsets.UTF_8), now);
        Sealing.Request r = Sealing.openRequest(ring(sk), b, s.envelope);
        Sealing.ReplayGuard g = new Sealing.ReplayGuard(0);
        g.check(r, now + 5);
        fails("sealed_replay", () -> g.check(r, now + 6));
        fails("sealed_stale", () -> new Sealing.ReplayGuard(0).check(r, now + 301));
        JSONObject ans = new JSONObject().put("sealed", java.util.Base64.getEncoder().encodeToString(r.sealResponse("application/json", "{\"ok\":true}".getBytes(StandardCharsets.UTF_8))));
        assertEquals(true, s.pending.openAnswer(ans).getBoolean("ok"));
        fails("sealed_invalid", () -> Sealing.sealRequest(Sealing.x25519Public(sk), b, "", new byte[0], now));
    }

    @Test public void jobKeysFailClosed() throws Exception {
        JSONObject v = vectors(), j = v.getJSONObject("jobKey");
        long now = j.getLong("now");
        JSONObject bundle = j.getJSONObject("bundle");
        // the node side reproduces the exact bundle (Ed25519 is deterministic)
        JSONObject mine = Sealing.signJobKey(unhex(j.getString("jobPub")), Sealing.ed25519Signer(unhex(j.getString("deviceSeed"))),
                bundle.getLong("iat"), bundle.getLong("exp"));
        assertEquals(bundle.getString("sig"), mine.getString("sig"));
        Sealing.JobKey k = Sealing.JobKey.parse(bundle);
        assertEquals(j.getString("fingerprint"), k.fingerprint());
        assertEquals(j.getString("short"), Sealing.shortFingerprint(k.fingerprint()));
        assertEquals(j.getString("fingerprint"), k.trust(now, j.getString("short"), false));
        fails("job_key_unpinned", () -> k.trust(now, null, false));
        fails("job_key_unpinned", () -> k.trust(now, " ", false));
        assertEquals(j.getString("fingerprint"), k.trust(now, null, true)); // explicit TOFU hands back the pin to store
        fails("job_key_mismatch", () -> k.trust(now, "0000 0000 0000 0000 0000", true));
        fails("job_key_unknown", () -> k.trust(bundle.getLong("exp"), j.getString("short"), false));
        JSONObject bad = new JSONObject(bundle.toString()).put("exp", bundle.getLong("exp") + 1);
        fails("sealed_invalid", () -> Sealing.JobKey.parse(bad).validate(now));
        JSONObject e = v.getJSONObject("jobKeyES256");
        Sealing.JobKey ek = Sealing.JobKey.parse(e.getJSONObject("bundle"));
        assertNotNull(ek.trust(e.getLong("now"), e.getString("fingerprint"), false));
        JSONObject ebad = new JSONObject(e.getJSONObject("bundle").toString()).put("iat", e.getJSONObject("bundle").getLong("iat") - 1);
        fails("sealed_invalid", () -> Sealing.JobKey.parse(ebad).validate(e.getLong("now")));
    }

    @Test public void proofOfPossessionAndCurves() throws Exception {
        JSONObject j = vectors().getJSONObject("jobKey");
        Sealing.JobKey k = Sealing.JobKey.parse(j.getJSONObject("bundle"));
        Sealing.DeviceSigner dev = Sealing.ed25519Signer(unhex(j.getString("deviceSeed")));
        String sig = java.util.Base64.getEncoder().encodeToString(dev.sign(Sealing.proofMessage("home-hub", "bm9uY2U=", k.kid)));
        k.verifyProof("home-hub", "bm9uY2U=", sig);
        fails("sealed_invalid", () -> k.verifyProof("home-hub", "other", sig));
        fails("sealed_invalid", () -> k.verifyProof("other-hub", "bm9uY2U=", sig)); // made for another hub
        fails("sealed_invalid", () -> k.verifyProof("home-hub", "", sig));
        String v1 = java.util.Base64.getEncoder().encodeToString(dev.sign(Sealing.utf8("aigw-device-pop-v1\nbm9uY2U=\n" + k.kid)));
        fails("sealed_invalid", () -> k.verifyProof("home-hub", "bm9uY2U=", v1));
        // es256 must be P-256: a P-384 device key is refused even with a valid signature
        java.security.KeyPairGenerator g = java.security.KeyPairGenerator.getInstance("EC");
        g.initialize(new java.security.spec.ECGenParameterSpec("secp384r1"));
        java.security.KeyPair kp = g.generateKeyPair();
        JSONObject b = new JSONObject(j.getJSONObject("bundle").toString());
        b.put("device", new JSONObject().put("alg", "es256").put("pub", java.util.Base64.getEncoder().encodeToString(kp.getPublic().getEncoded())));
        java.security.Signature s = java.security.Signature.getInstance("SHA256withECDSA");
        s.initSign(kp.getPrivate());
        s.update(Sealing.jobKeyMessage(b.getString("kid"), b.getString("pub"), b.getLong("iat"), b.getLong("exp")));
        b.put("sig", java.util.Base64.getEncoder().encodeToString(s.sign()));
        fails("sealed_invalid", () -> Sealing.JobKey.parse(b).validate(j.getLong("now")));
    }

    /** Bundle v2 (per-buyer keys, docs/E2E.md §3): the Go reference signature, and no confusion with v1. */
    @Test public void jobKeyV2() throws Exception {
        byte[] sk = new byte[32], seed = new byte[32];
        for (int i = 0; i < 32; i++) { sk[i] = (byte) (0x40 + i); seed[i] = (byte) (0x60 + i); }
        JSONObject b = Sealing.signJobKey(2, Sealing.x25519Public(sk), Sealing.ed25519Signer(seed), 1798761600L, 1799366400L);
        assertEquals(2, b.getInt("v"));
        assertEquals("/dCNwC7IiOVc4C4xeNE+vkDJ7USt3A3nYsAps5h6Z/5qtznwJdcCKfHSbTbPpp97wYbI+YvsFEZRt37xREpRDg==", b.getString("sig"));
        Sealing.JobKey k = Sealing.JobKey.parse(b);
        assertEquals(2, k.v);
        k.validate(1798761600L);
        k.verifyBuyerProof("home-hub", "bm9uY2U=", "aaaaaaaaaaaaaaaaaaaaaaaaaa",
                "74jh1FG1s+OM4AZc64IDZWmCMrajCQpkxcd6Fl8tvNEFxm5fexNqFAuw9o0QHpEy8sF0sZbGk1E4Iyh6HPEbDw==");
        fails("sealed_invalid", () -> k.verifyBuyerProof("home-hub", "bm9uY2U=", "bbbbbbbbbbbbbbbbbbbbbbbbbb",
                "74jh1FG1s+OM4AZc64IDZWmCMrajCQpkxcd6Fl8tvNEFxm5fexNqFAuw9o0QHpEy8sF0sZbGk1E4Iyh6HPEbDw=="));
        JSONObject asV1 = new JSONObject(b.toString()).put("v", 1);
        fails("sealed_invalid", () -> Sealing.JobKey.parse(asV1).validate(1798761600L));
        JSONObject v3 = new JSONObject(b.toString()).put("v", 3);
        fails("sealed_invalid", () -> Sealing.JobKey.parse(v3));
    }

    @Test public void replayGuardExpiresInOrder() throws Exception {
        byte[] sk = Sealing.newX25519Key();
        Sealing.Binding b = new Sealing.Binding("n", "m", "");
        long now = 1798761600;
        long[] real = {240_000}; // the guard's monotonic clock, ms since now (the wall clock never steps here)
        Sealing.ReplayGuard g = new Sealing.ReplayGuard(3, () -> real[0]);
        java.util.function.LongFunction<Sealing.Request> open = iat -> {
            try { return Sealing.openRequest(ring(sk), b, Sealing.sealRequest(Sealing.x25519Public(sk), b, "text/plain", new byte[0], iat).envelope); }
            catch (Sealing.SealingException e) { throw new RuntimeException(e); }
        };
        for (int i = 0; i < 3; i++) g.check(open.apply(now + 60L * i), now + 240);
        fails("busy", () -> g.check(open.apply(now + 240), now + 240));
        long at = now + 601;
        real[0] = 601_000;
        g.check(open.apply(at), at); // exactly the first entry expired
        fails("busy", () -> g.check(open.apply(at), at));
        Sealing.ReplayGuard g2 = new Sealing.ReplayGuard(0);
        g2.notBefore = now;
        fails("sealed_stale", () -> g2.check(open.apply(now - 1), now));
    }

    // F1: a step of the wall clock does not let a sealed request through twice (server/sealing/replay_clock_test.go).
    @Test public void replayGuardSurvivesWallClockSteps() throws Exception {
        byte[] sk = Sealing.newX25519Key();
        Sealing.Binding b = new Sealing.Binding("n", "m", "");
        long t0 = 1798761600;
        for (long jump : new long[]{7200, 601, 86400, -7200}) {
            long[] real = {0};
            Sealing.ReplayGuard g = new Sealing.ReplayGuard(0, () -> real[0]);
            Sealing.Request victim = Sealing.openRequest(ring(sk), b, Sealing.sealRequest(Sealing.x25519Public(sk), b, "text/plain", new byte[0], t0).envelope);
            g.check(victim, t0);
            real[0] = 30_000; // the wall clock steps by jump; a request issued at the stepped time arrives
            g.check(Sealing.openRequest(ring(sk), b, Sealing.sealRequest(Sealing.x25519Public(sk), b, "text/plain", new byte[0], t0 + jump).envelope), t0 + jump);
            real[0] = 60_000; // the clock is corrected
            fails("sealed_replay", () -> g.check(victim, t0 + 60));
        }
    }

    // F1, the other way: the real lifetime has passed, but the wall clock was set back so the request is fresh again.
    @Test public void replayGuardSurvivesClockSetBackAfterLifetime() throws Exception {
        byte[] sk = Sealing.newX25519Key();
        Sealing.Binding b = new Sealing.Binding("n", "m", "");
        long t0 = 1798761600;
        long[] real = {0};
        Sealing.ReplayGuard g = new Sealing.ReplayGuard(1, () -> real[0]);
        Sealing.Request victim = Sealing.openRequest(ring(sk), b, Sealing.sealRequest(Sealing.x25519Public(sk), b, "text/plain", new byte[0], t0).envelope);
        g.check(victim, t0);
        real[0] = 600_000 + 3_600_000; // an hour past its lifetime in real time; the node's clock reads t0 + 60
        fails("sealed_replay", () -> g.check(victim, t0 + 60));
        real[0] = 2 * 3_600_000; // both clocks past it: forgotten, the slot is free
        long late = t0 + 601;
        g.check(Sealing.openRequest(ring(sk), b, Sealing.sealRequest(Sealing.x25519Public(sk), b, "text/plain", new byte[0], late).envelope), late);
    }
}
