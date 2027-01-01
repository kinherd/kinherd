// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;

import org.json.JSONObject;
import org.junit.Test;

import java.io.IOException;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;

public class MarketTest {
    // Shapes of the hub's market API (GET /v1/listings, GET /v1/earnings?days=1).
    static final String LISTINGS = "{\"owner\":2,\"feePercent\":15,\"listings\":["
            + "{\"node\":\"tv\",\"model\":\"clip\",\"version\":\"1\",\"online\":true,\"class\":\"npu\",\"listing\":{\"id\":3,\"price\":0.0025},"
            + "\"price\":0.0025,\"pricePerSecond\":0.01,\"enabled\":true,\"visibility\":\"market\","
            + "\"suggestion\":{\"price\":0.000132,\"low\":0.0001,\"high\":0.000264,\"explanation\":\"22 ms p50\"}},"
            + "{\"node\":\"tv\",\"model\":\"mnv3\",\"listing\":null,\"price\":0,\"pricePerSecond\":0,\"enabled\":true,\"visibility\":\"private\"},"
            + "{\"node\":\"phone\",\"model\":\"clip\",\"price\":\"0.5\",\"enabled\":false,\"visibility\":\"market\"}]}";
    static final String EARNINGS = "{\"owner\":2,\"days\":1,\"earnings\":["
            + "{\"day\":\"2026-11-18\",\"node\":\"tv\",\"model\":\"clip\",\"requests\":40,\"gross\":0.1,\"fee\":0.015,\"net\":0.085,\"unverified\":2},"
            + "{\"day\":\"2026-11-18\",\"node\":\"tv\",\"model\":\"clip\",\"requests\":2,\"gross\":0.005,\"fee\":0.00075,\"net\":0.00425,\"unverified\":0},"
            + "{\"day\":\"2026-11-18\",\"node\":\"phone\",\"model\":\"clip\",\"requests\":9,\"net\":1}],\"total\":{\"requests\":51}}";

    @Test public void listingsAreFilteredToThisNode() throws Exception {
        Map<String, Market.Listing> m = Market.parseListings(LISTINGS, "tv");
        assertEquals(2, m.size());
        Market.Listing clip = m.get("clip");
        assertEquals(2500, clip.price);
        assertEquals(10_000, clip.perSecond);
        assertTrue(clip.market());
        assertTrue(clip.explicit);
        assertEquals(132, clip.suggested);
        assertEquals(100, clip.low);
        assertEquals(264, clip.high);
        assertEquals("22 ms p50", clip.explanation);
        Market.Listing mn = m.get("mnv3");
        assertFalse(mn.explicit);
        assertFalse(mn.market());
        assertEquals(-1, mn.suggested);
        Market.Listing phone = Market.parseListings(LISTINGS, "phone").get("clip");
        assertEquals(500_000, phone.price); // decimal strings are accepted too
        assertFalse(phone.enabled);
        assertTrue(Market.parseListings(LISTINGS, null).isEmpty());
        assertEquals(15.0, Market.feePercent(LISTINGS), 0);
    }

    @Test public void earningsSumTodayForThisNode() throws Exception {
        Map<String, Market.Today> t = Market.parseEarnings(EARNINGS, "tv");
        assertEquals(1, t.size());
        Market.Today c = t.get("clip");
        assertEquals(42, c.requests);
        assertEquals(89_250, c.net);
        assertEquals(15_750, c.fee);
        assertEquals(2, c.unverified);
        assertTrue(Market.parseEarnings("{\"earnings\":[]}", "tv").isEmpty());
    }

    @Test public void creditAmounts() {
        assertEquals(132, Market.micro(1.32E-4));
        assertEquals(1, Market.micro("0.000001"));
        assertEquals(0, Market.micro(null));
        assertEquals(0, Market.micro("abc"));
        assertEquals("0.0025", Market.amount(2500));
        assertEquals("1.5", Market.amount(1_500_000));
        assertEquals("0.000132", Market.amount(132));
        assertEquals("0", Market.amount(0));
        assertEquals("12", Market.amount(12_000_000));
        assertEquals("0.0025", Market.toJson(2500));
    }

    @Test public void priceInput() {
        assertEquals(2500, Market.parseCredits("0.0025"));
        assertEquals(2500, Market.parseCredits(" 0,0025 "));
        assertEquals(500_000, Market.parseCredits(".5"));
        assertEquals(1_000_000, Market.parseCredits("1"));
        assertEquals(0, Market.parseCredits("0"));
        assertEquals(1, Market.parseCredits("0.000001"));
        assertEquals(-1, Market.parseCredits("0.0000001")); // finer than a micro-credit
        assertEquals(-1, Market.parseCredits("-1"));
        assertEquals(-1, Market.parseCredits("1e-3"));
        assertEquals(-1, Market.parseCredits(""));
        assertEquals(-1, Market.parseCredits("."));
        assertEquals(-1, Market.parseCredits(null));
    }

    @Test public void percent() {
        assertEquals("15%", Market.percent(15));
        assertEquals("12.5%", Market.percent(12.5));
        assertEquals("0%", Market.percent(Double.NaN));
    }

    private static Market.State ok(long fetchedAt) throws Exception {
        return new Market.State(Market.Status.OK, "https://h", "tv", Market.parseListings(LISTINGS, "tv"), Market.parseEarnings(EARNINGS, "tv"),
                fetchedAt, null, 15);
    }

    @Test public void cards() throws Exception {
        assertEquals(Market.Card.Kind.HIDDEN, Market.card(null, "clip", 0).kind);
        assertEquals(Market.Card.Kind.HIDDEN, Market.card(Market.State.NOT_LINKED, "clip", 0).kind);
        Market.Card c = Market.card(ok(0), "clip", 0);
        assertEquals(Market.Card.Kind.LISTED, c.kind);
        assertEquals(42, c.today.requests);
        assertFalse(c.stale);
        assertFalse(c.free());
        assertEquals(Market.Chip.MARKET, Market.chip(c));
        Market.Card mn = Market.card(ok(0), "mnv3", 0);
        assertTrue(mn.free());
        assertEquals(0, mn.today.requests);
        assertEquals(Market.Chip.PRIVATE, Market.chip(mn));
        assertEquals(Market.Card.Kind.UNAVAILABLE, Market.card(ok(0), "unknown", 0).kind);
        Market.Card stale = Market.card(ok(1_000).with(Market.Status.OFFLINE, "timeout"), "clip", 1_000 + 5 * 60_000);
        assertTrue(stale.stale);
        assertEquals(5, stale.ageMinutes);
        assertEquals(Market.Card.Kind.FORBIDDEN, Market.card(new Market.State(Market.Status.FORBIDDEN, "https://h", "tv", null, null, 0, "", 0), "clip", 0).kind);
        assertEquals(Market.Card.Kind.LOADING, Market.card(new Market.State(Market.Status.LOADING, "https://h", null, null, null, 0, null, 0), "clip", 0).kind);
        assertEquals(Market.Chip.NONE, Market.chip(Market.card(null, "clip", 0)));
        Market.Card paused = Market.card(new Market.State(Market.Status.OK, "h", "phone", Market.parseListings(LISTINGS, "phone"), null, 1, null, 0), "clip", 1);
        assertEquals(Market.Chip.PAUSED, Market.chip(paused));
    }

    /** A scripted hub for {@link MarketRepository#fetch}. */
    static final class FakeHub implements MarketRepository.Hub {
        String base = "https://h", node = "tv";
        final List<Object> answers = new ArrayList<>();
        final List<String> paths = new ArrayList<>();
        @Override public String base() { return base; }
        @Override public String node() { return node; }
        @Override public MarketRepository.Response get(String path) throws IOException {
            paths.add(path);
            Object a = answers.remove(0);
            if (a instanceof IOException) throw (IOException) a;
            return (MarketRepository.Response) a;
        }
        @Override public MarketRepository.Response put(String path, String body) throws IOException {
            sent = body;
            return get(path);
        }
        String sent;
    }

    @Test public void fetchReadsListingsThenEarnings() {
        FakeHub h = new FakeHub();
        h.answers.add(new MarketRepository.Response(200, LISTINGS));
        h.answers.add(new MarketRepository.Response(200, EARNINGS));
        Market.State s = MarketRepository.fetch(h, null);
        assertEquals(Market.Status.OK, s.status);
        assertEquals("[/v1/listings, /v1/earnings?days=1]", h.paths.toString());
        assertEquals(2, s.listings.size());
        assertEquals(42, s.today.get("clip").requests);
        assertTrue(s.fetchedAtMs > 0);
        assertEquals(15.0, s.feePercent, 0);
    }

    @Test public void fetchKeepsListingsWhenEarningsFail() {
        FakeHub h = new FakeHub();
        h.answers.add(new MarketRepository.Response(200, LISTINGS));
        h.answers.add(new MarketRepository.Response(500, "{}"));
        Market.State s = MarketRepository.fetch(h, null);
        assertEquals(Market.Status.OK, s.status);
        assertTrue(s.today.isEmpty());
    }

    @Test public void forbiddenAndOffline() throws Exception {
        FakeHub h = new FakeHub();
        h.answers.add(new MarketRepository.Response(403, "{\"error\":{\"code\":\"forbidden\",\"message\":\"no\"}}"));
        Market.State f = MarketRepository.fetch(h, null);
        assertEquals(Market.Status.FORBIDDEN, f.status);
        assertEquals("no", f.error);

        h.answers.add(new IOException("timeout"));
        Market.State off = MarketRepository.fetch(h, null);
        assertEquals(Market.Status.OFFLINE, off.status);
        assertTrue(off.listings.isEmpty());

        Market.State prev = ok(123);
        h.answers.add(new IOException("timeout"));
        Market.State kept = MarketRepository.fetch(h, prev);
        assertEquals(Market.Status.OFFLINE, kept.status);
        assertSame(prev.listings, kept.listings);
        assertEquals(123, kept.fetchedAtMs);

        h.answers.add(new MarketRepository.Response(502, "bad gateway"));
        assertEquals(Market.Status.OFFLINE, MarketRepository.fetch(h, null).status);
    }

    @Test public void notLinkedOrNotWelcomed() {
        FakeHub h = new FakeHub();
        h.base = null;
        assertSame(Market.State.NOT_LINKED, MarketRepository.fetch(h, null));
        h.base = "https://h"; h.node = null;
        assertEquals(Market.Status.LOADING, MarketRepository.fetch(h, null).status);
        assertTrue(h.paths.isEmpty());
        assertNull(MarketRepository.fetch(h, null).node);
    }

    private static String withMarket(String value) { return LISTINGS.replace("\"feePercent\":15", "\"feePercent\":15,\"marketEnabled\":" + value); }

    private static Market.State fetched(String listings) {
        FakeHub h = new FakeHub();
        h.node = "phone";
        h.answers.add(new MarketRepository.Response(200, listings));
        h.answers.add(new MarketRepository.Response(200, EARNINGS));
        return MarketRepository.fetch(h, null);
    }

    @Test public void withTheMarketOnOrUnknownTheCardIsTheListing() {
        for (String listings : List.of(withMarket("true"), LISTINGS)) { // an older hub does not say
            Market.State s = fetched(listings);
            assertFalse(s.marketOff);
            Market.Card c = Market.card(s, "clip", s.fetchedAtMs);
            assertEquals(Market.Card.Kind.LISTED, c.kind);
            assertTrue(c.marketplace);
            assertEquals(9, c.today.requests);
            assertEquals(Market.Chip.PAUSED, Market.chip(c));
        }
    }

    @Test public void withTheMarketOffTheCardIsASwitch() {
        Market.State s = fetched(withMarket("false"));
        Market.Card c = Market.card(s, "clip", s.fetchedAtMs);
        assertEquals(Market.Card.Kind.SWITCH, c.kind);
        assertFalse(c.marketplace);
        assertFalse(c.listing.enabled);
        assertEquals(Market.Chip.PAUSED, Market.chip(c)); // the dashboard still says that the model is paused
        Market.Card stale = Market.card(s.with(Market.Status.OFFLINE, "timeout"), "clip", s.fetchedAtMs);
        assertEquals(Market.Card.Kind.SWITCH, stale.kind); // and stays one while the hub is away
        assertTrue(stale.stale);

        FakeHub tv = new FakeHub();
        tv.answers.add(new MarketRepository.Response(200, withMarket("false")));
        Market.State t = MarketRepository.fetch(tv, null);
        assertEquals("[/v1/listings]", tv.paths.toString()); // no sales to ask about
        for (String model : List.of("clip", "mnv3")) {
            Market.Card on = Market.card(t, model, t.fetchedAtMs);
            assertTrue(on.listing.enabled);
            assertEquals(Market.Chip.NONE, Market.chip(on)); // no price, no "Private"
            assertEquals(0, on.today.net);
        }
        assertEquals(Market.Card.Kind.UNAVAILABLE, Market.card(t, "unknown", 0).kind);
        assertFalse(Market.card(t, "unknown", 0).marketplace);
    }

    @Test public void beforeTheHubAnsweredNothingSpeaksOfAMarketplace() {
        FakeHub h = new FakeHub();
        h.answers.add(new IOException("timeout"));
        assertFalse(Market.card(MarketRepository.fetch(h, null), "clip", 0).marketplace);
        h.answers.add(new MarketRepository.Response(403, "{}"));
        assertFalse(Market.card(MarketRepository.fetch(h, null), "clip", 0).marketplace);
    }

    @Test public void theSwitchChangesNothingElse() throws Exception {
        FakeHub h = new FakeHub();
        h.answers.add(new MarketRepository.Response(200, "{}"));
        assertNull(MarketRepository.put(h, "clip", -1, null, false));
        assertEquals("[/v1/listings]", h.paths.toString());
        JSONObject sent = new JSONObject(h.sent);
        assertEquals(3, sent.length());
        assertEquals("tv clip false", sent.get("node") + " " + sent.get("model") + " " + sent.get("enabled"));
        h.answers.add(new MarketRepository.Response(403, "{}"));
        assertEquals("FORBIDDEN", MarketRepository.put(h, "clip", -1, null, true));
        h.answers.add(new IOException("timeout"));
        assertEquals("timeout", MarketRepository.put(h, "clip", 2500, "market", true));
        assertEquals(5, new JSONObject(h.sent).length());
        h.node = null;
        assertEquals("not connected to the hub", MarketRepository.put(h, "clip", -1, null, true));
    }
}
