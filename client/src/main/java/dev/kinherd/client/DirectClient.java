// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import android.graphics.Bitmap;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.io.InterruptedIOException;
import java.net.SocketTimeoutException;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.function.LongSupplier;
import java.util.function.Supplier;

/**
 * The direct LAN path (docs/DIRECT.md): asks the hub where to run a model ({@code POST /v1/route} with the client's
 * own LAN addresses), then tries the hub's {@code "direct"} candidates in order, each with a short connect timeout and
 * TLS pinned to the node's {@code certSha256}, presenting the candidate's ticket. The first answer wins; on a
 * failure before the node got the whole request, or on an error answer, the next candidate is tried, and when none
 * works the caller ({@link Router}) moves on to the relay. When the request was sent but no usable answer came back
 * (read timeout, dropped connection: {@link OutcomeUnknownException}) the node may have run and billed it, so nothing
 * else is tried and the exception goes to the caller.
 *
 * <ul>
 *   <li><b>Ticket reuse:</b> a single-use ticket (no {@code "uses"}) means a fresh route for every call. A multi-use
 *       ticket ({@code "uses": N} on the candidate or the answer, usually with {@code "reusable": true}) is cached per
 *       model with the candidate that worked and reused for up to N runs or until {@link #REUSE_MARGIN_MS} before
 *       {@code expiresAt}, then a new route is fetched. Any failure on a cached ticket drops it. Candidates of one
 *       node share its ticket, so once that node has answered (even with an error) its other endpoints are skipped.</li>
 *   <li><b>Negative cache:</b> when the hub offers no direct node, or every candidate was unreachable (another VLAN, a
 *       firewall), direct is skipped for that model, so calls do not pay for it each time. How long follows the
 *       answer's {@code "directUnavailable"} ({@link #skipMs}): {@code no_node_near} (or absent) and "every candidate
 *       unreachable" back off over consecutive misses, {@link #MISS_BACKOFF_MS} (5 s, 15 s, then {@link #SKIP_MS}), reset
 *       by the next direct answer, because one such answer can catch a node between two advertisements (its listener
 *       restarting) right after a transport failure; {@code quota_reserved} 5 s, {@code insufficient_credits} 30 s (and the call ends in a
 *       {@link PaymentRequiredException} if no other path serves it), {@code disabled} 10 min. A hub without
 *       {@code /v1/route} is skipped for {@link #UNSUPPORTED_MS}. {@link #invalidate} (network change) clears
 *       everything.</li>
 *   <li>No Wi-Fi / Ethernet address (mobile data): direct is not tried at all.</li>
 * </ul>
 * <b>Priced tickets</b> (marketplace) come with a {@code "receiptKey"}: every call then carries
 * {@code X-Use-Receipt} for its use number ({@link UseReceipts}); the key stays in memory with the cached ticket only.
 * Concurrent calls on one cached priced ticket claim consecutive seqs; if they reach the node out of order, the later
 * one is refused, the ticket is dropped and the next call fetches a new route.
 *
 * <p>Results carry {@link Result#routeMs()} (0 for a cached ticket), {@link Result#callMs()} and the candidate's
 * {@link Result#price()}. Thread-safe; free of
 * Android calls except the {@link Bitmap} type, so it runs in JVM tests.
 */
final class DirectClient implements Router.DirectPath {
    static final long SKIP_MS = 60_000, UNSUPPORTED_MS = 10 * 60_000, REUSE_MARGIN_MS = 10_000;
    static final int MAX_CANDIDATES = 16;
    /** Skips after the 1st, 2nd, 3rd and later consecutive misses (no node near / every candidate unreachable). */
    static final long[] MISS_BACKOFF_MS = {5_000, 15_000, SKIP_MS};

    /** Values of the route answer's {@code "directUnavailable"} (docs/DIRECT.md): why it offered no direct node. */
    static final String NO_NODE_NEAR = "no_node_near", QUOTA_RESERVED = "quota_reserved", INSUFFICIENT_CREDITS = "insufficient_credits",
            DISABLED = "disabled";

    /** True for the reasons that back off over consecutive misses ({@link #MISS_BACKOFF_MS}) instead of {@link #skipMs}. */
    static boolean backsOff(String directUnavailable) { return directUnavailable == null || NO_NODE_NEAR.equals(directUnavailable); }

    /** The skip after {@code misses} consecutive misses (1 = the first). */
    static long missSkipMs(int misses) { return MISS_BACKOFF_MS[Math.max(0, Math.min(misses, MISS_BACKOFF_MS.length) - 1)]; }

    /**
     * How long direct is skipped after a route answer without direct candidates, by {@code directUnavailable}; for
     * {@code no_node_near} (or absent) this is the cap that {@link #MISS_BACKOFF_MS} reaches.
     */
    static long skipMs(String directUnavailable) {
        if (directUnavailable == null) return SKIP_MS;
        switch (directUnavailable) {
            case QUOTA_RESERVED: return 5_000;          // the node's quota is held for its owner right now; retry soon
            case INSUFFICIENT_CREDITS: return 30_000;
            case DISABLED: return 10 * 60_000;          // direct switched off for this key / hub
            default: return SKIP_MS;                    // no_node_near and values this client does not know
        }
    }

    /** A parsed route answer: its direct candidates and, when there are none, the hub's reason (null if not given). */
    static final class Route {
        final List<Candidate> candidates;
        final String directUnavailable;
        Route(List<Candidate> candidates, String directUnavailable) { this.candidates = candidates; this.directUnavailable = directUnavailable; }
    }

    /** A hub that can answer {@code POST /v1/route}. */
    interface Hub {
        String label();
        /** Returns the JSON answer; throws {@link GatewayException} for an error answer. */
        String route(String body) throws IOException;
    }

    /** Runs a model on one node endpoint with a ticket, TLS pinned to {@code certSha256}. */
    interface NodeCaller {
        /** {@code receipt}: the {@code X-Use-Receipt} value, or null for a free ticket. */
        Result run(String url, String certSha256, String ticket, String receipt, String modelId, byte[] jpeg, int connectMs, int readMs)
                throws IOException;
    }

    interface Encoder { byte[] jpeg(Bitmap b) throws IOException; }

    /** The device's LAN addresses ({@code 192.0.2.78}) and prefixes ({@code 192.0.2.0/24}); empty off the LAN. */
    static final class LocalNet {
        static final LocalNet NONE = new LocalNet(Collections.emptyList(), Collections.emptyList());
        final List<String> addrs, subnets;
        LocalNet(List<String> addrs, List<String> subnets) {
            this.addrs = Collections.unmodifiableList(new ArrayList<>(addrs));
            this.subnets = Collections.unmodifiableList(new ArrayList<>(subnets));
        }
    }

    static final class Candidate {
        final String node, url, certSha256, ticket;
        final long expiresMs;
        /** Runs the ticket grants (1 = single-use). */
        final int uses;
        /** Price per use in credits (null when the hub gave none). */
        final Double price;
        /** Receipt signer of a priced ticket (holds the receipt key, in memory only), or null for a free ticket. */
        final UseReceipts.Signer signer;
        /** {@code "direct-lan"} or {@code "direct-public"}: the hub's {@code "path"}, else from the URL's host. */
        String path;
        Candidate(String node, String url, String certSha256, String ticket, long expiresMs, int uses) {
            this(node, url, certSha256, ticket, expiresMs, uses, null, null);
        }
        Candidate(String node, String url, String certSha256, String ticket, long expiresMs, int uses, Double price, UseReceipts.Signer signer) {
            this.node = node; this.url = url; this.certSha256 = certSha256; this.ticket = ticket; this.expiresMs = expiresMs;
            this.uses = Math.max(1, uses); this.price = price; this.signer = signer;
            this.path = pathOfUrl(url);
        }

        String receipt(int seq, byte[] body) { return signer == null ? null : signer.receipt(seq, body); }

        @Override public String toString() { return node + " " + url; } // never the ticket or the receipt key
    }

    /** Marketplace preferences sent with every route request (null = the key's defaults). */
    static final class Market {
        static final Market NONE = new Market(null, null);
        final String preference;
        final Double maxPrice;
        Market(String preference, Double maxPrice) { this.preference = preference; this.maxPrice = maxPrice; }
    }

    private static final class Skip {
        final long until;
        final String why;
        Skip(long until, String why) { this.until = until; this.why = why; }
    }

    /** A multi-use ticket that worked, with the uses claimed so far (the next call's receipt seq is used + 1). */
    private static final class Reuse {
        final Candidate candidate;
        final AtomicInteger used;
        final long until;
        Reuse(Candidate candidate, int used, long until) { this.candidate = candidate; this.used = new AtomicInteger(used); this.until = until; }
    }

    private final List<Hub> hubs;
    private final NodeCaller caller;
    private final Encoder encoder;
    private final Supplier<LocalNet> net;
    private final LongSupplier clock;
    private final int connectMs, readMs;
    private final Market market;
    private final ConcurrentHashMap<String, Skip> skips = new ConcurrentHashMap<>();
    private final ConcurrentHashMap<String, Reuse> reuse = new ConcurrentHashMap<>();
    /** Consecutive misses per model (no node near / every candidate unreachable); cleared by a direct answer. */
    private final ConcurrentHashMap<String, Integer> misses = new ConcurrentHashMap<>();
    private final AtomicLong generation = new AtomicLong();

    DirectClient(List<Hub> hubs, NodeCaller caller, Encoder encoder, Supplier<LocalNet> net, LongSupplier clock, int connectMs, int readMs) {
        this(hubs, caller, encoder, net, clock, connectMs, readMs, Market.NONE);
    }

    DirectClient(List<Hub> hubs, NodeCaller caller, Encoder encoder, Supplier<LocalNet> net, LongSupplier clock, int connectMs, int readMs,
                 Market market) {
        this.market = market == null ? Market.NONE : market;
        this.hubs = Collections.unmodifiableList(new ArrayList<>(hubs));
        this.caller = caller; this.encoder = encoder; this.net = net; this.clock = clock;
        this.connectMs = connectMs; this.readMs = readMs;
    }

    @Override public Result run(String modelId, String version, Bitmap bitmap, List<String> attempts, PaymentRequiredException[] pay)
            throws IOException {
        if (hubs.isEmpty()) return null;
        String key = modelId + "@" + (version == null ? "" : version);
        long now = clock.getAsLong(), gen = generation.get();
        Skip skip = skips.get(key);
        if (skip != null && now < skip.until) {
            attempts.add("direct: skipped for " + (skip.until - now + 999) / 1000 + " s (" + skip.why + ")");
            return null;
        }
        LocalNet n = net.get();
        if (n == null || n.addrs.isEmpty()) {
            attempts.add("direct: no Wi-Fi or Ethernet address");
            return null;
        }
        byte[] jpeg = null;

        // 1. a cached multi-use ticket
        Reuse r = reuse.get(key);
        if (r != null) {
            int seq = now >= r.until ? Integer.MAX_VALUE : r.used.incrementAndGet();
            if (seq > r.candidate.uses) {
                reuse.remove(key, r);
            } else {
                Candidate c = r.candidate;
                jpeg = encoder.jpeg(bitmap);
                long t0 = clock.getAsLong();
                try {
                    Result res = caller.run(c.url, c.certSha256, c.ticket, c.receipt(seq, jpeg), modelId, jpeg, connectMs, readMs);
                    if (res == null) throw new GatewayException("protocol", 0, "no result");
                    if (seq >= c.uses) reuse.remove(key, r);
                    misses.remove(key);
                    return res.timed(0, clock.getAsLong() - t0).priced(c.price).servedOn(c.path);
                } catch (IOException e) {
                    rethrowInterrupt(e);
                    reuse.remove(key, r);
                    attempts.add("direct " + c.node + " " + c.url + " (cached ticket): " + reason(e));
                    if (e instanceof OutcomeUnknownException) {          // it may have run: no other node, no relay
                        skip(key, now + missSkipMs(miss(key, gen)), "no answer from " + c.node, gen);
                        throw e;
                    }
                }
            }
        }

        // 2. a fresh route
        Route route = null;
        long ttl = SKIP_MS, routeMs = 0;
        String body = body(modelId, version, n, market);
        for (Hub h : hubs) {
            long t0 = clock.getAsLong();
            try {
                route = parseRoute(h.route(body), clock.getAsLong());
                routeMs = clock.getAsLong() - t0;
                break;
            } catch (IOException e) {
                rethrowInterrupt(e);
                attempts.add("direct: route via " + h.label() + ": " + reason(e));
                if (e instanceof GatewayException && ((GatewayException) e).status == 404 && "not_found".equals(((GatewayException) e).code))
                    ttl = UNSUPPORTED_MS; // a hub without /v1/route (e.g. the phone as LAN hub)
                if (e instanceof GatewayException && ((GatewayException) e).status == 402) ttl = 0; // credits / price: the relay says so too
                if (e instanceof PaymentRequiredException && pay != null && pay[0] == null) pay[0] = (PaymentRequiredException) e;
            }
        }
        if (route == null) { if (ttl > 0) skip(key, now + ttl, "no route from the hub", gen); return null; }
        List<Candidate> cands = route.candidates;
        if (cands.isEmpty()) {
            String why = route.directUnavailable, text = unavailableText(why);
            attempts.add("direct: the hub offered no node (" + text + ")");
            if (INSUFFICIENT_CREDITS.equals(why) && pay != null && pay[0] == null)
                pay[0] = new PaymentRequiredException(INSUFFICIENT_CREDITS, "not enough credits for a direct run");
            skip(key, now + (backsOff(why) ? missSkipMs(miss(key, gen)) : skipMs(why)), text, gen);
            return null;
        }

        if (jpeg == null) jpeg = encoder.jpeg(bitmap);
        Set<String> spent = new HashSet<>();   // node + ticket pairs a node has already consumed
        boolean answered = false;
        for (Candidate c : cands) {
            String id = c.node + "\n" + c.ticket;
            if (spent.contains(id)) continue;
            if (c.expiresMs > 0 && clock.getAsLong() >= c.expiresMs) { attempts.add("direct " + c.node + ": ticket expired"); continue; }
            long t0 = clock.getAsLong();
            try {
                // use 1 of this ticket (an endpoint that never got the request did not consume it)
                Result res = caller.run(c.url, c.certSha256, c.ticket, c.receipt(1, jpeg), modelId, jpeg, connectMs, readMs);
                if (res == null) throw new GatewayException("protocol", 0, "no result");
                if (c.uses > 1 && c.expiresMs > 0 && generation.get() == gen)
                    reuse.put(key, new Reuse(c, 1, c.expiresMs - REUSE_MARGIN_MS));
                misses.remove(key);
                return res.timed(routeMs, clock.getAsLong() - t0).priced(c.price).servedOn(c.path);
            } catch (IOException e) {
                rethrowInterrupt(e);
                attempts.add("direct " + c.node + " " + c.url + ": " + reason(e));
                if (e instanceof OutcomeUnknownException) {              // it may have run: no other node, no relay
                    skip(key, now + missSkipMs(miss(key, gen)), "no answer from " + c.node, gen);
                    throw e;
                }
                if (e instanceof GatewayException && ((GatewayException) e).status > 0) { spent.add(id); answered = true; }
            }
        }
        if (!answered) skip(key, now + missSkipMs(miss(key, gen)), "nodes unreachable from this network", gen);
        return null;
    }

    @Override public void invalidate() {
        generation.incrementAndGet();
        skips.clear();
        reuse.clear();
        misses.clear();
    }

    /** Counts one more consecutive miss for {@code key} and returns the count (1 when the generation changed meanwhile). */
    private int miss(String key, long gen) {
        if (generation.get() != gen) return 1;
        return misses.merge(key, 1, (a, b) -> Math.min(a + b, 1_000));
    }

    private void skip(String key, long until, String why, long gen) {
        if (generation.get() == gen) skips.put(key, new Skip(until, why));
    }

    static String routeBody(String modelId, String version, LocalNet n) { return body(modelId, version, n, Market.NONE); }

    static String body(String modelId, String version, LocalNet n, Market m) {
        try {
            JSONObject o = new JSONObject().put("model", modelId);
            if (version != null) o.put("version", version);
            if (m != null && m.preference != null) o.put("preference", m.preference);
            if (m != null && m.maxPrice != null) o.put("maxPrice", m.maxPrice.doubleValue());
            JSONObject client = new JSONObject().put("addrs", new JSONArray(n.addrs.subList(0, Math.min(16, n.addrs.size()))));
            if (!n.subnets.isEmpty()) client.put("subnets", new JSONArray(n.subnets.subList(0, Math.min(16, n.subnets.size()))));
            return o.put("client", client).toString();
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /**
     * The {@code "direct"} candidates of a route answer, in the hub's order (malformed ones dropped). {@code uses}
     * comes from the candidate, else from the answer (default 1).
     */
    static List<Candidate> parse(String answer) throws GatewayException { return parse(answer, 0); }

    static List<Candidate> parse(String answer, long nowMs) throws GatewayException { return parseRoute(answer, nowMs).candidates; }

    private static String unavailableText(String why) {
        if (why == null || NO_NODE_NEAR.equals(why)) return "no node near this device";
        switch (why) {
            case QUOTA_RESERVED: return "node quota reserved";
            case INSUFFICIENT_CREDITS: return "insufficient credits";
            case DISABLED: return "direct disabled by the hub";
            default: return why.length() > 40 ? why.substring(0, 40) : why;
        }
    }

    /** {@link #parse} plus the answer's {@code "directUnavailable"} (tolerated absent; empty means absent). */
    static Route parseRoute(String answer, long nowMs) throws GatewayException {
        JSONObject o;
        try { o = new JSONObject(answer); } catch (JSONException e) { throw new GatewayException("protocol", 0, "route answer is not JSON"); }
        JSONArray a = o.optJSONArray("candidates");
        if (a == null) throw new GatewayException("protocol", 0, "route answer has no candidates");
        int defUses = Math.max(1, o.optInt("uses", 1));
        List<Candidate> out = new ArrayList<>();
        for (int i = 0; i < a.length() && out.size() < MAX_CANDIDATES; i++) {
            JSONObject c = a.optJSONObject(i);
            if (c == null || !"direct".equals(c.optString("type"))) continue;
            String url = c.optString("url", ""), pin = DirectHttps.normalizePin(c.optString("certSha256", null)), ticket = c.optString("ticket", "");
            if (url.isEmpty() || pin == null || ticket.isEmpty() || ticket.length() > 4096) continue;
            long exp = 0;
            String e = c.optString("expiresAt", "");
            if (!e.isEmpty()) try { exp = Instant.parse(e).toEpochMilli(); } catch (RuntimeException ignored) {}
            JSONObject pr = c.optJSONObject("price");
            Double price = pr != null && pr.has("credits") ? pr.optDouble("credits") : null;
            UseReceipts.Signer signer = null;
            if (c.has("receiptKey")) {
                byte[] seed;
                try { seed = java.util.Base64.getDecoder().decode(c.optString("receiptKey", "")); } catch (IllegalArgumentException x) { continue; }
                String jti = UseReceipts.jti(ticket);
                if (seed.length != 32 || jti == null) continue;     // a priced ticket we cannot sign for is useless
                signer = new UseReceipts.Signer(seed, jti);
                java.util.Arrays.fill(seed, (byte) 0);
            }
            Candidate cand = new Candidate(c.optString("node", "?"), url, pin, ticket, exp, Math.max(1, c.optInt("uses", defUses)), price, signer);
            String p = c.optString("path", "");
            if (Result.PATH_DIRECT_LAN.equals(p) || Result.PATH_DIRECT_PUBLIC.equals(p)) cand.path = p;
            out.add(cand);
        }
        String why = o.optString("directUnavailable", "");
        return new Route(out, why.isEmpty() ? null : why);
    }

    /** {@code "direct-lan"} when {@code url}'s host is a private IP literal, else {@code "direct-public"} (no DNS lookups). */
    static String pathOfUrl(String url) {
        String host;
        try { host = java.net.URI.create(url).getHost(); } catch (RuntimeException e) { return Result.PATH_DIRECT_PUBLIC; }
        return privateLiteral(host) ? Result.PATH_DIRECT_LAN : Result.PATH_DIRECT_PUBLIC;
    }

    /** True for a private IP literal: RFC 1918, IPv6 ULA (fc00::/7), link-local or loopback. Host names are not. */
    static boolean privateLiteral(String host) {
        if (host == null || host.isEmpty()) return false;
        String h = host.startsWith("[") && host.endsWith("]") ? host.substring(1, host.length() - 1) : host;
        int z = h.indexOf('%');
        if (z >= 0) h = h.substring(0, z);
        boolean v4 = h.matches("\\d{1,3}(\\.\\d{1,3}){3}"), v6 = h.indexOf(':') >= 0 && h.matches("[0-9A-Fa-f:.]+");
        if (!v4 && !v6) return false;     // a host name: never resolved here
        try {
            java.net.InetAddress a = java.net.InetAddress.getByName(h);   // a literal: parsed, no lookup
            if (a.isSiteLocalAddress() || a.isLoopbackAddress() || a.isLinkLocalAddress()) return true;
            byte[] b = a.getAddress();
            return b.length == 16 && (b[0] & 0xfe) == 0xfc;              // IPv6 unique local
        } catch (java.net.UnknownHostException e) {
            return false;
        }
    }

    private static void rethrowInterrupt(IOException e) throws IOException {
        if (e instanceof InterruptedIOException && !(e instanceof SocketTimeoutException)) throw e;
    }

    private static String reason(Exception e) {
        String m = e.getMessage();
        return m == null || m.isEmpty() ? e.getClass().getSimpleName() : m;
    }
}
