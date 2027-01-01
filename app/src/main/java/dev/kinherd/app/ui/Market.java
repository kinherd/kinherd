// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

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
        /** "private" or "market". */
        public String visibility = "private";
        /** The hub's suggested price, or -1. */
        public long suggested = -1, low = -1, high = -1;
        public String explanation;
        public boolean market() { return "market".equals(visibility); }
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
            JSONObject s = r.optJSONObject("suggestion");
            if (s != null) {
                l.suggested = s.has("price") ? micro(s.opt("price")) : -1;
                l.low = s.has("low") ? micro(s.opt("low")) : -1;
                l.high = s.has("high") ? micro(s.opt("high")) : -1;
                String e = s.optString("explanation", "");
                l.explanation = e.isEmpty() ? null : e;
            }
            out.put(l.model, l);
        }
        return out;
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
        /** Free for everybody but the owner's own keys (private, price 0): the chip says "Private". */
        public boolean free() { return listing != null && listing.price == 0 && listing.perSecond == 0; }
    }

    /** The dashboard model row's chip. */
    public enum Chip { NONE, MARKET, PRIVATE, PAUSED }

    public static Chip chip(Card c) {
        if (c == null || c.listing == null) return Chip.NONE;
        if (!c.listing.enabled) return Chip.PAUSED;
        if (c.kind == Card.Kind.SWITCH) return Chip.NONE;
        return c.listing.market() ? Chip.MARKET : Chip.PRIVATE;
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
