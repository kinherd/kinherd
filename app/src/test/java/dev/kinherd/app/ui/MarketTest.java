// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;

import org.json.JSONObject;
import org.junit.Test;
import org.w3c.dom.NodeList;

import java.io.File;
import java.io.IOException;
import java.lang.reflect.Field;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;

import javax.xml.parsers.DocumentBuilderFactory;

import dev.kinherd.app.R;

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

    // ---- who sets the price: answers recorded from hubs of this and the last version ----

    /** The hub's price table says 10; the owner of the device may ask 1 to 100. */
    static final String TABLE = "{\"price\":10,\"low\":10,\"high\":10,\"cost\":0,\"energy\":0,\"marketMedian\":null,\"marketListings\":0,\"latencyMs\":0,"
            + "\"latencySource\":\"\",\"class\":\"\",\"platformMin\":1,\"platformMax\":100,\"explanation\":\"the price list of this hub\"}";
    /** The same hub, for a model that its table does not name. */
    static final String NOT_IN_TABLE = TABLE.replace("\"price\":10,\"low\":10,\"high\":10", "\"price\":0,\"low\":0,\"high\":0");
    /** The last version with the same table: it suggests from the latency and charges the table's price, 10. */
    static final String OLD = "{\"price\":1,\"low\":1,\"high\":2,\"cost\":0.005017,\"energy\":0.000017,\"marketMedian\":null,\"marketListings\":0,\"latencyMs\":500,"
            + "\"latencySource\":\"default\",\"class\":\"gpu\",\"platformMin\":1,\"platformMax\":100,\"explanation\":\"500 ms p50 (default) on gpu × 1 → 0.005 compute + "
            + "0.000017 energy (5 W, €0.25/kWh); clamped to the platform range 1–100 = suggested 1, typical 1–2\"}";
    /** And while two other devices share the model: its three numbers are equal by chance. */
    static final String OLD_EQUAL = OLD.replace("\"high\":2", "\"high\":1").replace("\"marketMedian\":null,\"marketListings\":0", "\"marketMedian\":0,\"marketListings\":2")
            .replace("; clamped", "; market median 0 over 2 listing(s) → (0.005017 + 0) / 2; clamped").replace("typical 1–2", "typical 1–1");
    /** A hub without credits. */
    static final String NO_CREDITS = "{\"price\":0.005017,\"low\":0.002508,\"high\":0.010034,\"cost\":0.005017,\"energy\":0.000017,\"marketMedian\":null,"
            + "\"marketListings\":0,\"latencyMs\":500,\"latencySource\":\"default\",\"class\":\"gpu\",\"platformMin\":0.0001,\"platformMax\":1,\"explanation\":\"500 ms p50 "
            + "(default) on gpu × 1 → 0.005 compute + 0.000017 energy (5 W, €0.25/kWh) = suggested 0.005017, typical 0.002508–0.010034\"}";

    private static String kept(String price, String visibility) {
        return "{\"id\":1,\"owner\":2,\"node\":\"tv\",\"model\":\"clip\",\"price\":" + price + ",\"pricePerSecond\":0,\"enabled\":true,\"visibility\":\""
                + visibility + "\",\"updatedAt\":\"2027-01-01T21:05:14.389Z\"}";
    }

    /** The card of a device on a hub that answers with this price and suggestion. */
    private static Market.Card on(String price, String visibility, String suggestion, boolean marketEnabled) {
        FakeHub h = new FakeHub();
        h.answers.add(new MarketRepository.Response(200, "{\"feePercent\":15,\"listings\":[{\"node\":\"tv\",\"model\":\"clip\",\"version\":\"1\",\"online\":true,"
                + "\"class\":\"gpu\",\"listing\":" + kept(price, visibility) + ",\"price\":" + price + ",\"pricePerSecond\":0,\"enabled\":true,\"visibility\":\"" + visibility
                + "\",\"suggestion\":" + suggestion + "}],\"marketEnabled\":" + marketEnabled + ",\"owner\":2}"));
        h.answers.add(new MarketRepository.Response(200, "{\"days\":1,\"earnings\":[],\"owner\":2,\"total\":{}}"));
        Market.State s = MarketRepository.fetch(h, null);
        return Market.card(s, "clip", s.fetchedAtMs);
    }

    private static Market.PriceForm form(Market.Card c) { return new Market.PriceForm(c.listing, "CLIP"); }

    /** What the person reads: the string of strings.xml with its values. */
    private static String read(Market.Text t) throws Exception {
        if (t == null) return null;
        String name = null;
        for (Field f : R.string.class.getFields()) if (f.getInt(null) == t.id) name = f.getName();
        File here = new File("src/main/res/values/strings.xml");
        NodeList l = DocumentBuilderFactory.newInstance().newDocumentBuilder().parse(here.isFile() ? here : new File("app", here.getPath())).getElementsByTagName("string");
        for (int i = 0; i < l.getLength(); i++)
            if (l.item(i).getAttributes().getNamedItem("name").getNodeValue().equals(name))
                return String.format(l.item(i).getTextContent().replace("\\u00A0", " ").replace("\\'", "'"), t.args);
        throw new AssertionError("no string " + name);
    }

    /** Saves what was typed on a hub that answers so: what {@link MarketRepository#put} says, and the price that was sent. */
    private static String save(Market.Card c, String typed, int code, String answer) throws Exception {
        FakeHub h = new FakeHub();
        h.answers.add(new MarketRepository.Response(code, answer));
        String said = MarketRepository.put(h, "clip", form(c).parse(typed), "market", true);
        return new JSONObject(h.sent).get("price") + " -> " + said;
    }

    private static String saved(String price) { return "{\"listings\":[" + kept(price, "market") + "]}"; }

    @Test public void aChatModelSaysWhoCanUseIt() throws Exception {
        Market.Card market = on("10", "market", TABLE, true), own = on("10", "private", TABLE, true);
        assertEquals("Anyone on the hub's marketplace", read(Market.chatUsers(true, market)));
        assertEquals("You and the groups you share this device with", read(Market.chatUsers(true, own)));
        market.listing.enabled = false;
        assertTrue(read(Market.chatUsers(true, market)).startsWith("Paused: "));
        assertEquals("no signed package: its owner's, whatever the hub lists", "Only you", read(Market.chatUsers(false, market)));
        assertNull("no marketplace", Market.chatUsers(true, on("10", "private", TABLE, false)));
        assertNull("the hub did not answer yet", Market.chatUsers(true, Market.card(null, "clip", 0)));
    }

    /** The phone trusts the key of the package, but the hub does not have that package: it offers the model to nobody else. */
    @Test public void aChatModelTheHubKeepsForItsOwnerSaysOnlyYou() throws Exception {
        for (boolean marketplace : new boolean[] {true, false}) {
            for (String visibility : List.of("market", "private")) {
                Market.Card c = on("10", visibility, TABLE + ",\"ownerOnly\":true", marketplace);
                assertEquals(visibility, "Only you", read(Market.chatUsers(true, c)));
            }
        }
        Market.Card paused = on("10", "market", TABLE + ",\"ownerOnly\":true", true);
        paused.listing.enabled = false;
        assertTrue("not even for its owner", read(Market.chatUsers(true, paused)).startsWith("Paused: "));
        assertEquals("Anyone on the hub's marketplace", read(Market.chatUsers(true, on("10", "market", TABLE + ",\"ownerOnly\":false", true))));
    }

    @Test public void whereOwnersSetPricesTheSuggestedOneCountsUntilTheyDo() throws Exception {
        Market.Card c = on("0", "market", TABLE, true);
        assertTrue(c.listing.ownPrice());
        assertFalse(c.free());
        assertEquals("10 credits (suggested)", read(c.price()));
        assertEquals("10 credits (suggested)", read(c.shortPrice()));
        assertNull(c.suggestion()); // said already
        Market.PriceForm f = form(c);
        assertEquals("Price for a small request", read(f.title));
        assertEquals("Your price", read(f.hint));
        assertEquals("Jobs for this model on this device", read(f.enabled));
        assertEquals("", f.price);
        assertEquals("Suggested: 10. Allowed: 1 to 100. Empty: follow the suggested price.", read(f.helper));
        assertEquals("0 -> null", save(c, "", 200, saved("0")));
        assertEquals("0 -> null", save(c, " ", 200, saved("0")));
        assertEquals("4.5 -> null", save(c, "4,5", 200, saved("4.5")));
        assertEquals("12 -> null", save(c, "12", 200, saved("12")));
        assertEquals(-1, f.parse("ten"));
        assertEquals("Write the price as a number, such as 10 or 4.5.", read(f.invalid));

        Market.Card own = on("12", "market", TABLE, true);
        assertEquals("12 credits", read(own.price()));
        assertEquals("10 credits", read(own.suggestion()));
        assertEquals("12", form(own).price);
        assertEquals("0 -> null", save(own, "", 200, saved("0"))); // back to the suggested price

        // A price per second left from the older mode is not charged, so nobody sees it.
        Map<String, Market.Listing> m = Market.parseListings("{\"listings\":[{\"node\":\"tv\",\"model\":\"clip\",\"price\":0,\"pricePerSecond\":3,\"suggestion\":" + TABLE + "}]}", "tv");
        assertEquals(0, m.get("clip").perSecond);

        Market.Card notShared = on("0", "private", TABLE, true);
        assertTrue(notShared.free());
        assertEquals("Free", read(notShared.price()));
        assertEquals("10 credits", read(notShared.suggestion()));
    }

    /** A number from before the hub had credits is not the owner's price: the dialog starts empty, and sharing follows the suggested one. */
    @Test public void aPriceStoredBeforeTheHubHadCreditsIsNotSentBack() throws Exception {
        for (String price : List.of("0.007514", "0.0001", "7.514")) {
            Market.Card c = on(price, "private", TABLE, true);
            assertEquals("Free", read(c.price()));
            assertEquals("10 credits", read(c.suggestion()));
            assertEquals("", form(c).price);
            assertEquals("0 -> null", save(c, form(c).price, 200, saved("0")));
            assertEquals(price, form(on(price, "market", TABLE, true)).price); // on the market it counts
            assertEquals(price, form(on(price, "private", NO_CREDITS, true)).price); // and so in the older mode
        }
        Map<String, Market.Listing> paused = Market.parseListings("{\"listings\":[{\"node\":\"tv\",\"model\":\"clip\",\"price\":0.007514,\"enabled\":false,"
                + "\"visibility\":\"market\",\"suggestion\":" + TABLE + "}]}", "tv");
        assertEquals(0, paused.get("clip").price);
        for (String price : List.of("1", "4.5", "12", "100", "120")) assertEquals(price, form(on(price, "private", TABLE, true)).price);
        assertEquals("7.31", form(on("7.31", "private", TABLE.replace("\"price\":10,", "\"price\":7.31,"), true)).price); // the suggested price itself
    }

    @Test public void aRefusedPriceIsExplainedByTheHub() throws Exception {
        String why = "price: 1 to 100 credits for a small request of clip-l14-336, with at most two digits that count, such as 12 or 4.5 (suggested: 10)";
        String answer = "{\"error\":{\"code\":\"bad_request\",\"message\":\"listings[0]: " + why + "\"}}";
        Market.Card c = on("0", "market", TABLE, true);
        assertEquals("101 -> " + why, save(c, "101", 400, answer));
        assertEquals("7.31 -> " + why, save(c, "7,31", 400, answer));
        assertEquals("12 -> HTTP 400: ", save(c, "12", 400, "{}"));
        assertEquals("12 -> HTTP 503: try again", save(c, "12", 503, "{\"error\":{\"message\":\"try again\"}}"));
    }

    /** Limits that are newer than the price: the nearest allowed price is charged, and the card names that one. */
    @Test public void aPriceOutsideNewLimitsShowsWhatIsCharged() throws Exception {
        Market.Card c = on("60", "market", TABLE.replace("\"platformMax\":100", "\"platformMax\":50"), true);
        assertEquals("50 credits", read(c.price()));
        assertEquals("60", form(c).price);
        assertEquals("4 credits", read(on("2", "market", TABLE.replace("\"platformMin\":1,", "\"platformMin\":4,"), true).price()));
    }

    /** The hub's limits leave one price: the dialog shows it, and saving the switches sends the price the hub has, which it always takes. */
    @Test public void aFixedPriceIsShownAndNotAsked() throws Exception {
        String fixed = TABLE.replace("\"platformMin\":1,", "\"platformMin\":10,").replace("\"platformMax\":100", "\"platformMax\":10");
        for (String price : List.of("0", "60")) {
            Market.Card c = on(price, "market", fixed, true);
            assertEquals(price.equals("0") ? "10 credits (suggested)" : "10 credits", read(c.price()));
            Market.PriceForm f = form(c);
            assertTrue(f.fixed);
            assertEquals("10", f.price);
            assertEquals("The price is fixed on this hub.", read(f.helper));
            assertEquals(price + " -> null", save(c, f.price, 200, saved(price)));
        }
        assertFalse(form(on("0", "market", TABLE, true)).fixed);
    }

    @Test public void aModelTheTableDoesNotNameHasNoSuggestion() throws Exception {
        Market.Card c = on("0", "private", NOT_IN_TABLE, true);
        assertFalse(c.listing.ownPrice());
        assertEquals("Free", read(c.price()));
        assertNull(c.suggestion());
        assertNull(form(c).helper);
        String why = "clip has no price in this hub's price table; it can only be shared for credits once it has one";
        assertEquals("0 -> " + why, save(c, "0", 400, "{\"error\":{\"code\":\"bad_request\",\"message\":\"listings[0]: " + why + "\"}}"));
    }

    @Test public void anOlderHubWithAPriceTableSetsThePriceItself() throws Exception {
        for (String suggestion : List.of(OLD, OLD_EQUAL)) {
            Market.Card c = on("0", "market", suggestion, true);
            assertFalse(c.listing.ownPrice());
            assertFalse(c.free());
            assertEquals("Price set by the hub", read(c.price()));
            assertEquals("Price set by the hub", read(c.shortPrice()));
            assertNull(c.suggestion()); // 1 is not what this hub charges
            Market.PriceForm f = form(c);
            assertEquals("Price for CLIP", read(f.title));
            assertEquals("Price per request", read(f.hint));
            assertEquals("Listing enabled", read(f.enabled));
            assertEquals("0", f.price);
            assertEquals("Hub suggests 1 (typical 1–" + (suggestion.equals(OLD) ? "2)" : "1)"), read(f.helper));
            assertEquals(-1, f.parse(""));
            assertEquals("Enter an amount like 0.0025 (up to 6 decimals)", read(f.invalid));
            assertEquals("0 -> null", save(c, f.price, 200, saved("0")));
            assertEquals("12 -> " + MarketRepository.FIXED_PRICES, save(c, "12", 200, saved("0")));
            assertEquals("Free", read(on("0", "private", suggestion, true).price()));
        }
        assertEquals("This hub has fixed prices.", read(new Market.Text(R.string.market_fixed_prices)));
    }

    /** The older mode without a price table: the price per request and per second, as before. */
    @Test public void anOlderHubWithoutAPriceTableKeepsItsTexts() throws Exception {
        Market.Card c = Market.card(ok(1), "clip", 1);
        assertEquals("0.0025 credits per request", read(c.price()));
        assertEquals("0.0025 credits", read(c.shortPrice()));
        assertEquals(10_000, c.listing.perSecond);
        assertEquals("0.000132 credits (typical 0.0001–0.000264)", read(c.suggestion()));
        assertEquals("0.0025", form(c).price);
        assertEquals("Hub suggests 0.000132 (typical 0.0001–0.000264)", read(form(c).helper));
        assertEquals("0.003 -> null", save(c, "0,003", 200, saved("0.003")));
    }

    @Test public void aHubWithoutCreditsHasNoPrice() throws Exception {
        for (String visibility : List.of("private", "market")) {
            Market.Card c = on("0", visibility, NO_CREDITS, false);
            assertEquals(Market.Card.Kind.SWITCH, c.kind); // on / off, and no dialog
            assertTrue(c.free());
            assertEquals("Free", read(c.price()));
            assertFalse(c.listing.ownPrice());
        }
        FakeHub h = new FakeHub();
        h.answers.add(new MarketRepository.Response(200, saved("0.5")));
        assertNull(MarketRepository.put(h, "clip", -1, null, false)); // the switch sends no price and compares none
        assertFalse(new JSONObject(h.sent).has("price"));
    }
}
