// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import dev.kinherd.app.R;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.math.BigDecimal;
import java.math.RoundingMode;
import java.util.Collections;
import java.util.HashMap;
import java.util.Map;

/**
 * This node's marketplace listings and today's sales, as read from the hub with the node key
 * ({@code GET /v1/listings}, {@code GET /v1/earnings?days=1}): pure parsing, the
 * per-model card model and credit formatting, so all of it is unit tested. Credit amounts are kept as integer
 * micro-credits (1 credit = 1 000 000), like the hub.
 */
public final class Market {
    private Market() {}

    /** Where the data stands. */
    public enum Status {
        /** Not linked to a hub (hub role, unpaired, local only): no card. */
        NOT_LINKED,
        /** First fetch in flight. */
        LOADING,
        OK,
        /** The hub refused the node key (401 / 403): prices are managed on the hub dashboard. */
        FORBIDDEN,
        /** Network / TLS / 5xx failure; earlier data (if any) is kept and shown as stale. */
        OFFLINE
    }

    /** One node × model row of {@code GET /v1/listings}. */
    public static final class Listing {
        public String model;
        public long price, perSecond;
        public boolean enabled = true, explicit;
        /** The hub offers the model to its owner only, whatever {@link #visibility} says. A hub that does not say: false. */
        public boolean ownerOnly;
        /** "private" or "market". */
        public String visibility = "private";
        /** The hub's suggested price, or -1. */
        public long suggested = -1, low = -1, high = -1;
        /** The lowest and the highest price the hub allows, or -1. */
        public long min = -1, max = -1;
        /** What the suggestion was measured from ("live", "registry", "default"); empty: nothing, it is a price from the hub's table. */
        public String latencySource = "";
        public String explanation;
        public boolean market() { return "market".equals(visibility); }
        /**
         * Whether this device's own price for a small request counts, 0 meaning the suggested one. Such a hub suggests the
         * price of its table. An older hub with a table takes no own price, and always names a latency source.
         */
        public boolean ownPrice() { return suggested > 0 && max > 0 && latencySource.isEmpty(); }
        /**
         * Where {@link #ownPrice} counts, whether {@link #price} gives way to the suggested one when this device goes on the
         * market (docs/CREDITS.md, "Prices stored before"): too low, or with more than two digits that count.
         */
        boolean leftover() {
            return !(enabled && market()) && price > 0 && price != suggested
                    && (price < min || BigDecimal.valueOf(price).stripTrailingZeros().precision() > 2);
        }
        /** Where {@link #ownPrice} counts, what the hub charges for a small request: its limits may be newer than the price. */
        long charged() { return price == 0 ? suggested : Math.min(Math.max(price, min), max); }
    }

    /** Today's (UTC) sales of one model on this node to other owners, from {@code GET /v1/earnings?days=1}. */
    public static final class Today {
        public long requests, gross, fee, net, unverified;
    }

    /** A fetch result. Immutable once published. */
    public static final class State {
        public final Status status;
        /** Hub https base ("https://ai.example.com"), for the dashboard link; null when not linked. */
        public final String hubBase;
        public final String node;
        public final Map<String, Listing> listings;
        public final Map<String, Today> today;
        /** When {@link #listings} were fetched (0: never). */
        public final long fetchedAtMs;
        public final String error;
        public final double feePercent;
        /** The hub says it has no marketplace. An older hub does not say: false. */
        public final boolean marketOff;

        public State(Status status, String hubBase, String node, Map<String, Listing> listings, Map<String, Today> today, long fetchedAtMs,
                     String error, double feePercent) {
            this(status, hubBase, node, listings, today, fetchedAtMs, error, feePercent, false);
        }

        State(Status status, String hubBase, String node, Map<String, Listing> listings, Map<String, Today> today, long fetchedAtMs,
              String error, double feePercent, boolean marketOff) {
            this.status = status; this.hubBase = hubBase; this.node = node;
            this.listings = listings == null ? Collections.emptyMap() : Collections.unmodifiableMap(listings);
            this.today = today == null ? Collections.emptyMap() : Collections.unmodifiableMap(today);
            this.fetchedAtMs = fetchedAtMs; this.error = error; this.feePercent = feePercent;
            this.marketOff = marketOff;
        }

        public static final State NOT_LINKED = new State(Status.NOT_LINKED, null, null, null, null, 0, null, 0);

        /** The same data with another status (a failed refresh keeps what was fetched before). */
        public State with(Status s, String err) { return new State(s, hubBase, node, listings, today, fetchedAtMs, err, feePercent, marketOff); }
    }

    // ---- parsing ----

    /** {@code GET /v1/listings} → this node's rows by model id. */
    public static Map<String, Listing> parseListings(String json, String node) throws JSONException {
        Map<String, Listing> out = new HashMap<>();
        JSONArray rows = new JSONObject(json).optJSONArray("listings");
        if (rows == null) return out;
        for (int i = 0; i < rows.length(); i++) {
            JSONObject r = rows.optJSONObject(i);
            if (r == null || node == null || !node.equals(r.optString("node")) || r.optString("model").isEmpty()) continue;
            Listing l = new Listing();
            l.model = r.optString("model");
            l.price = micro(r.opt("price"));
            l.perSecond = micro(r.opt("pricePerSecond"));
            l.enabled = r.optBoolean("enabled", true);
            String v = r.optString("visibility", "private");
            l.visibility = v.isEmpty() ? "private" : v;
            l.explicit = r.optJSONObject("listing") != null;
            l.ownerOnly = r.optBoolean("ownerOnly");
            JSONObject s = r.optJSONObject("suggestion");
            if (s != null) {
                l.suggested = s.has("price") ? micro(s.opt("price")) : -1;
                l.low = s.has("low") ? micro(s.opt("low")) : -1;
                l.high = s.has("high") ? micro(s.opt("high")) : -1;
                l.min = s.has("platformMin") ? micro(s.opt("platformMin")) : -1;
                l.max = s.has("platformMax") ? micro(s.opt("platformMax")) : -1;
                l.latencySource = s.optString("latencySource", "");
                String e = s.optString("explanation", "");
                l.explanation = e.isEmpty() ? null : e;
                if (l.ownPrice()) {
                    l.perSecond = 0; // such a hub charges per request only
                    if (l.leftover()) l.price = 0; // or the dialog would send it back as the owner's price
                }
            }
            out.put(l.model, l);
        }
        return out;
    }

    /** The answer of {@code PUT /v1/listings} for one model → the price the hub keeps now, or {@code sent} when it does not say. */
    static long storedPrice(String json, long sent) {
        try {
            JSONArray rows = new JSONObject(json).optJSONArray("listings");
            JSONObject r = rows == null ? null : rows.optJSONObject(0);
            return r == null || !r.has("price") ? sent : micro(r.opt("price"));
        } catch (JSONException e) {
            return sent;
        }
    }

    /** {@code GET /v1/earnings?days=1} → this node's sales by model id (summed over the rows, i.e. today). */
    public static Map<String, Today> parseEarnings(String json, String node) throws JSONException {
        Map<String, Today> out = new HashMap<>();
        JSONArray rows = new JSONObject(json).optJSONArray("earnings");
        if (rows == null) return out;
        for (int i = 0; i < rows.length(); i++) {
            JSONObject r = rows.optJSONObject(i);
            if (r == null || node == null || !node.equals(r.optString("node"))) continue;
            Today t = out.computeIfAbsent(r.optString("model"), k -> new Today());
            t.requests += r.optLong("requests");
            t.gross += micro(r.opt("gross"));
            t.fee += micro(r.opt("fee"));
            t.net += micro(r.opt("net"));
            t.unverified += r.optLong("unverified");
        }
        return out;
    }

    /** {@code GET /v1/listings} → the platform fee in percent (0 when absent). */
    public static double feePercent(String json) {
        try { return new JSONObject(json).optDouble("feePercent", 0); } catch (JSONException e) { return 0; }
    }

    /** {@code GET /v1/listings} → whether the hub says {@code "marketEnabled": false}. */
    static boolean marketOff(String json) {
        try { return !new JSONObject(json).optBoolean("marketEnabled", true); } catch (JSONException e) { return false; }
    }

    /** A JSON credit amount (number or decimal string, as the hub writes and accepts) → micro-credits; 0 if unparsable. */
    static long micro(Object v) {
        if (v == null || v == JSONObject.NULL) return 0;
        try {
            BigDecimal d = v instanceof BigDecimal ? (BigDecimal) v : new BigDecimal(v.toString().trim());
            return d.movePointRight(6).setScale(0, RoundingMode.HALF_UP).longValueExact();
        } catch (RuntimeException e) {
            return 0;
        }
    }

    /** Micro-credits → the JSON decimal the hub accepts ("0.0025"). */
    public static String toJson(long micro) { return amount(micro); }

    /** User input ("0.0025", "0,0025", " .5 ") → micro-credits, or -1 when not a non-negative amount with ≤ 6 decimals. */
    public static long parseCredits(String s) {
        if (s == null) return -1;
        String t = s.trim().replace(',', '.');
        if (t.isEmpty() || !t.matches("\\d*\\.?\\d*") || t.equals(".")) return -1;
        try {
            BigDecimal d = new BigDecimal(t.startsWith(".") ? "0" + t : t);
            if (d.stripTrailingZeros().scale() > 6) return -1;
            return d.movePointRight(6).longValueExact();
        } catch (RuntimeException e) {
            return -1;
        }
    }

    // ---- formatting ----

    /** Micro-credits as a plain amount: 2 500 → "0.0025", 1 500 000 → "1.5", 0 → "0" (never exponent notation). */
    public static String amount(long micro) {
        return BigDecimal.valueOf(micro, 6).stripTrailingZeros().toPlainString();
    }

    /** A string of the app and the values in it: which one is chosen here, and so unit tested. */
    public static final class Text {
        public final int id;
        public final Object[] args;
        Text(int id, Object... args) { this.id = id; this.args = args; }
    }

    // ---- "Edit price" ----

    /** What the dialog shows for a listing, and what it sends. */
    static final class PriceForm {
        final Text title, hint, helper, enabled, invalid;
        /** The field's text at first. */
        final String price;
        /** The hub's limits leave one price: the field shows it and takes no other, and saving keeps the price as it is. */
        final boolean fixed;
        private final boolean own;
        private final long kept;

        PriceForm(Listing l, String model) {
            own = l.ownPrice();
            fixed = own && l.min == l.max;
            kept = l.price;
            title = own ? new Text(R.string.market_own_title) : new Text(R.string.market_edit_title, model);
            hint = new Text(own ? R.string.market_own_hint : R.string.market_edit_price_hint);
            enabled = new Text(own ? R.string.section_model_jobs : R.string.market_edit_enabled);
            invalid = new Text(own ? R.string.market_own_invalid : R.string.market_edit_invalid);
            price = fixed ? amount(l.charged()) : own && l.price == 0 ? "" : amount(l.price);
            helper = fixed ? new Text(R.string.market_own_fixed)
                    : own ? new Text(R.string.market_own_helper, amount(l.suggested), amount(Math.max(0, l.min)), amount(l.max))
                    : l.suggested > 0 ? new Text(R.string.market_edit_suggested, amount(l.suggested), amount(Math.max(0, l.low)), amount(Math.max(0, l.high)))
                    : null;
        }

        /** The price to send for what was typed, or -1: not an amount. Nothing typed: 0, the suggested price. */
        long parse(String typed) { return fixed ? kept : own && typed.trim().isEmpty() ? 0 : parseCredits(typed); }
    }

    // ---- the card ----

    /** What the model-detail card / dashboard chip shows for one model. */
    public static final class Card {
        public enum Kind {
            HIDDEN, LOADING, LISTED, FORBIDDEN, UNAVAILABLE,
            /** The hub has no marketplace: only whether this device takes jobs for the model, on or off. */
            SWITCH
        }
        public Kind kind = Kind.HIDDEN;
        public Listing listing;
        /** Today's sales (zeros when none). */
        public Today today = new Today();
        /** Data older than a refresh that failed: show its age. */
        public boolean stale;
        public long ageMinutes;
        public String hubBase;
        /** The hub answered and did not say that it has no marketplace: the card may speak of one. */
        public boolean marketplace;
        /** Nobody pays for it: price 0, and not shared for credits. */
        public boolean free() { return listing != null && !priced() && !(marketplace && listing.market()); }

        private boolean priced() { return listing.price > 0 || listing.perSecond > 0; }

        /** What a request costs. Names no number that the hub would not charge. */
        public Text price() {
            Listing l = listing;
            if (free()) return new Text(R.string.market_free);
            if (!l.ownPrice()) return priced() ? new Text(R.string.market_price_value, amount(l.price)) : new Text(R.string.market_price_by_hub);
            return new Text(l.price == 0 ? R.string.market_price_suggested : R.string.market_amount, amount(l.charged()));
        }

        /** {@link #price} for the small label on the home screen. */
        public Text shortPrice() {
            Text p = price();
            return p.id == R.string.market_price_value ? new Text(R.string.market_amount, p.args) : p;
        }

        /** What the hub suggests, or null: nothing, or {@link #price} says it, or the hub sets the price itself. */
        public Text suggestion() {
            Listing l = listing;
            if (l.suggested <= 0 || !priced() && !free()) return null;
            return l.ownPrice() ? new Text(R.string.market_amount, amount(l.suggested))
                    : new Text(R.string.market_suggested_range, amount(l.suggested), amount(Math.max(0, l.low)), amount(Math.max(0, l.high)));
        }
    }

    /** The dashboard model row's chip. */
    public enum Chip { NONE, MARKET, PRIVATE, PAUSED }

    public static Chip chip(Card c) {
        if (c == null || c.listing == null) return Chip.NONE;
        if (!c.listing.enabled) return Chip.PAUSED;
        if (c.kind == Card.Kind.SWITCH) return Chip.NONE;
        return c.listing.market() ? Chip.MARKET : Chip.PRIVATE;
    }

    /** Who can use the chat model with card {@code c}, in the words of a picture model's card; null: the hub does not say. */
    static Text chatUsers(boolean signed, Card c) {
        if (!signed || c.listing != null && c.listing.enabled && c.listing.ownerOnly) return new Text(R.string.chat_visibility_owner);
        if (c.kind != Card.Kind.LISTED) return null;
        return new Text(!c.listing.enabled ? R.string.market_paused_body : c.listing.market() ? R.string.market_visibility_market : R.string.market_visibility_private);
    }

    /** "15%" / "12.5%" for the platform fee. */
    public static String percent(double p) {
        if (Double.isNaN(p) || p < 0) p = 0;
        BigDecimal d = BigDecimal.valueOf(p).setScale(2, RoundingMode.HALF_UP).stripTrailingZeros();
        return d.toPlainString() + "%";
    }

    /**
     * The card for {@code modelId}. LISTED when the hub knows this node × model (implicit rows count: every model of
     * an online node has one), SWITCH when that hub has no marketplace; UNAVAILABLE when offline with nothing cached or the hub does not list this model yet.
     */
    public static Card card(State s, String modelId, long nowMs) {
        Card c = new Card();
        if (s == null || s.status == Status.NOT_LINKED) return c;
        c.hubBase = s.hubBase;
        c.marketplace = s.fetchedAtMs > 0 && !s.marketOff;
        if (s.status == Status.FORBIDDEN) { c.kind = Card.Kind.FORBIDDEN; return c; }
        Listing l = s.listings.get(modelId);
        if (l == null) {
            c.kind = s.status == Status.LOADING && s.fetchedAtMs == 0 ? Card.Kind.LOADING : Card.Kind.UNAVAILABLE;
            return c;
        }
        c.kind = s.marketOff ? Card.Kind.SWITCH : Card.Kind.LISTED;
        c.listing = l;
        Today t = s.today.get(modelId);
        if (t != null) c.today = t;
        c.stale = s.status == Status.OFFLINE;
        c.ageMinutes = s.fetchedAtMs <= 0 ? 0 : Math.max(0, (nowMs - s.fetchedAtMs) / 60_000);
        return c;
    }
}
