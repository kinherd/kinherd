// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.trust.Ed25519;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.Base64;

/** Priced tickets (rpk): the node serves a use only with the buyer's receipt for exactly that use over the received body. */
public class ReceiptTest {
    /** The direct-listener fixture (API, verifier with the vector key, usage sink capturing frames). */
    final DirectListenerTest fx = new DirectListenerTest();

    @org.junit.Before public void setUp() throws Exception { fx.setUp(); }

    @org.junit.After public void tearDown() { fx.tearDown(); }

    static final byte[] RSEED = TicketVerifierTest.hex("202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f");
    static final String RPK = "Kay64UG8yvCyLhqU000LxzYeUm0L/hLIl5S8kyKWbdc=", JTI = "0123456789abcdef0123456789abcdef";
    static final String VECTOR = "1.4VfiqOYEaknkKBZJkN5NcglGT5Of61SVvkbdtSyGXn_zRk0_cJdtCaDrNTDGwg2tDhQdnmV1tECxMuOyBlCzAw";

    static String receipt(byte[] seed, String jti, int seq, byte[] body) {
        byte[] msg = (jti + "." + seq + "." + Receipts.sha256Hex(body)).getBytes(StandardCharsets.UTF_8);
        return seq + "." + Base64.getUrlEncoder().withoutPadding().encodeToString(Ed25519.sign(seed, msg));
    }

    @Test public void docVector() throws Exception {
        assertEquals(RPK, Base64.getEncoder().encodeToString(Ed25519.publicKey(RSEED)));
        assertEquals("2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", Receipts.sha256Hex("hello".getBytes(StandardCharsets.UTF_8)));
        assertEquals(VECTOR, receipt(RSEED, JTI, 1, "hello".getBytes(StandardCharsets.UTF_8)));
        byte[] rpk = Base64.getDecoder().decode(RPK);
        Receipts.verify(rpk, JTI, Receipts.parse(VECTOR), Receipts.sha256Hex("hello".getBytes(StandardCharsets.UTF_8)));
        String[] bad = {VECTOR.replaceFirst("^1", "2"), VECTOR};
        try { Receipts.verify(rpk, JTI, Receipts.parse(bad[0]), Receipts.sha256Hex("hello".getBytes())); fail("seq 2"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.receipt); }
        try { Receipts.verify(rpk, JTI.replace('0', 'f'), Receipts.parse(VECTOR), Receipts.sha256Hex("hello".getBytes())); fail("jti"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.receipt); }
        try { Receipts.verify(rpk, JTI, Receipts.parse(VECTOR), Receipts.sha256Hex("hellO".getBytes())); fail("body"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.receipt); }
        try { Receipts.verify(Ed25519.publicKey(new byte[32]), JTI, Receipts.parse(VECTOR), Receipts.sha256Hex("hello".getBytes())); fail("key"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.receipt); }
        for (String h : new String[]{null, "", "1", "01." + VECTOR.substring(2), "0." + VECTOR.substring(2), "1.abc", "x." + VECTOR.substring(2)})
            try { Receipts.parse(h); fail(String.valueOf(h)); } catch (TicketVerifier.Rejected e) { assertTrue(e.receipt); }
    }

    String priced(int uses) {
        long iat = fx.now.get() / 1000;
        return TicketVerifierTest.sign("{\"v\":1,\"kid\":\"" + TicketVerifierTest.KID + "\",\"sub\":\"9\",\"cn\":\"bob-app\",\"node\":\"pixel-7-pro\","
                + "\"model\":\"clip\",\"ver\":\"7\",\"jti\":\"" + JTI + "\",\"iat\":" + iat + ",\"exp\":" + (iat + 60) + ",\"uses\":" + uses
                + ",\"price\":132,\"listing\":4,\"rpk\":\"" + RPK + "\"}");
    }

    ApiResponse run(String ticket, String receipt, byte[] body) {
        java.util.Map<String, String> h = new java.util.HashMap<>();
        h.put("authorization", "Ticket " + ticket);
        if (receipt != null) h.put("x-use-receipt", receipt);
        h.put("content-length", String.valueOf(body.length));
        return fx.api.handleDirect(new dev.kinherd.app.api.ApiRequest("POST", "/v1/models/clip/run", h, "192.168.100.78",
                new java.io.ByteArrayInputStream(body)), fx.tickets, fx.usage);
    }

    @Test public void receiptsGateEveryUse() throws Exception {
        String t = priced(3);
        byte[] a = "photo-a".getBytes(StandardCharsets.UTF_8), b = "photo-b".getBytes(StandardCharsets.UTF_8);

        ApiResponse missing = run(t, null, a);
        assertEquals(401, missing.status);
        assertEquals("invalid_receipt", DirectListenerTest.code(missing));
        assertEquals(0, fx.tickets.served(JTI));              // nothing consumed

        assertEquals("invalid_receipt", DirectListenerTest.code(run(t, receipt(RSEED, JTI, 2, a), a)));   // out of order
        assertEquals("invalid_receipt", DirectListenerTest.code(run(t, receipt(RSEED, JTI, 1, b), a)));   // signed another body
        assertEquals("invalid_receipt", DirectListenerTest.code(run(t, receipt(new byte[32], JTI, 1, a), a))); // another key
        assertEquals(0, fx.tickets.served(JTI));

        String r1 = receipt(RSEED, JTI, 1, a);
        assertEquals(200, run(t, r1, a).status);
        assertEquals("invalid_receipt", DirectListenerTest.code(run(t, r1, a))); // replayed receipt
        assertEquals(200, run(t, receipt(RSEED, JTI, 2, b), b).status);
        assertEquals(200, run(t, receipt(RSEED, JTI, 3, a), a).status);
        ApiResponse up = run(t, receipt(RSEED, JTI, 4, a), a);
        assertEquals("invalid_ticket", DirectListenerTest.code(up));
        assertTrue(up.body.contains("used up"));

        fx.usage.tick();
        JSONArray items = new JSONArray();
        for (String f : fx.frames) { JSONArray x = new JSONObject(f).getJSONArray("items"); for (int i = 0; i < x.length(); i++) items.put(x.get(i)); }
        assertEquals(3, items.length());                   // refused requests are not uses
        JSONObject first = items.getJSONObject(0);
        assertEquals(1, first.getInt("seq"));
        assertEquals(r1, first.getString("receipt"));
        assertEquals(Receipts.sha256Hex(a), first.getString("bodySha256"));
        assertEquals(2, items.getJSONObject(1).getInt("seq"));
        assertEquals(Receipts.sha256Hex(b), items.getJSONObject(1).getString("bodySha256"));
    }

    @Test public void freeTicketsNeedNoReceiptButReportTheBodyHash() throws Exception {
        ApiResponse r = fx.call("POST", "/v1/models/clip/run", "Ticket " + fx.ticket("pixel-7-pro", "clip", "7"), new byte[]{1, 2});
        assertEquals(200, r.status);
        fx.usage.tick();
        JSONObject item = new JSONObject(fx.frames.get(0)).getJSONArray("items").getJSONObject(0);
        assertEquals(Receipts.sha256Hex(new byte[]{1, 2}), item.getString("bodySha256"));
        assertFalse(item.has("receipt"));
    }

    static final String V3 = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiOSIsImNuIjoiYm9iLWFwcCIsIm5vZGUiOiJ0diIsIm1vZGVsIjoiZWZmaWNpZW50bmV0LWxpdGU0IiwidmVyIjoiMiIsImp0aSI6IjAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVmIiwiaWF0IjoxNzk4NzYxNjAwLCJleHAiOjE3OTg3NjE2NjAsInVzZXMiOjEwMCwicHJpY2UiOjEzMiwibGlzdGluZyI6NH0.-hPzS8ZhkJH_BJQkVzP8juFUwdOR_Fky8mPov3opRwRK50OoFloV8qSWcLl81_D_7pRxCJQ9rHX7KAR9IbW6AQ";
    static final String V4 = "eyJ2IjoxLCJraWQiOiI1NjQ3NWFhNzU0NjM0NzRjIiwic3ViIjoiOSIsImNuIjoiYm9iLWFwcCIsIm5vZGUiOiJ0diIsIm1vZGVsIjoiZWZmaWNpZW50bmV0LWxpdGU0IiwidmVyIjoiMiIsImp0aSI6IjAxMjM0NTY3ODlhYmNkZWYwMTIzNDU2Nzg5YWJjZGVmIiwiaWF0IjoxNzk4NzYxNjAwLCJleHAiOjE3OTg3NjE2NjAsInVzZXMiOjEwMCwicHJpY2UiOjEzMiwibGlzdGluZyI6NCwicnBrIjoiS2F5NjRVRzh5dkN5TGhxVTAwMEx4elllVW0wTC9oTElsNVM4a3lLV2JkYz0ifQ.mjSV8vT2A1p8jX6YdfNk2M8iC1pKB2-f-0a_aA09MEapvOBIZVB_fe4jWfIlmF82985hike9-UFmC9PgTRAgDw";

    /** Vectors 3 and 4 of docs/DIRECT.md: 100 uses (101st refused), and vector 4's rpk is the receipt vector's key. */
    @Test public void docVectors3And4() throws Exception {
        java.util.concurrent.atomic.AtomicLong now = new java.util.concurrent.atomic.AtomicLong(1798761600_000L);
        TicketVerifier v = new TicketVerifier(now::get, () -> "tv");
        v.setKeys(java.util.Map.of(TicketVerifierTest.KID, Base64.getDecoder().decode(TicketVerifierTest.PUB_B64)));
        for (int i = 1; i <= 100; i++) assertEquals(i, v.verify(V3, "efficientnet-lite4", "2").seq);
        try { v.verify(V3, "efficientnet-lite4", "2"); fail("101st use"); }
        catch (TicketVerifier.Rejected e) { assertTrue(e.getMessage().contains("used up")); }

        TicketVerifier w = new TicketVerifier(now::get, () -> "tv");
        w.setKeys(java.util.Map.of(TicketVerifierTest.KID, Base64.getDecoder().decode(TicketVerifierTest.PUB_B64)));
        TicketVerifier.Ticket t = w.check(V4, "efficientnet-lite4", "2");
        assertEquals(RPK, Base64.getEncoder().encodeToString(t.rpk));
        assertEquals(0, t.seq);
        Receipts.verify(t.rpk, t.jti, Receipts.parse(VECTOR), Receipts.sha256Hex("hello".getBytes(StandardCharsets.UTF_8)));
        try { w.consume(t, 2); fail("seq 2 first"); } catch (TicketVerifier.Rejected e) { assertTrue(e.receipt); }
        assertEquals(1, w.consume(t, 1).seq);
        try { w.consume(t, 1); fail("seq 1 again"); } catch (TicketVerifier.Rejected e) { assertTrue(e.receipt); }
    }
}
