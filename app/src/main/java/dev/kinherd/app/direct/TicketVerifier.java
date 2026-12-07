// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.trust.Ed25519;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.function.Supplier;
import java.util.regex.Pattern;

/**
 * Checks the hub's direct-connection tickets (docs/DIRECT.md): {@code base64url(payload JSON) "." base64url(Ed25519
 * signature over the payload bytes)}, payload {@code {"v":1,"kid","sub","cn","node","model","ver"?,"jti","iat","exp"}}
 * (times in Unix seconds).
 *
 * <p>A ticket is accepted when its {@code kid} is one of the keys the hub sent in its {@code welcome} (over the
 * authenticated, pinned hub link; never from anywhere else), the signature verifies, {@code iat}/{@code exp} hold
 * within ±{@link #SKEW_MS}, {@code node} is this node's name, {@code model} is the model in the URL, {@code ver} (if
 * present) is the installed version, and its {@code jti} has been used fewer than {@code uses} times (optional
 * {@code "uses": N}, 1..{@link #MAX_USES}; absent = 1, a single-use ticket). Each accepted use gets its sequence
 * number {@link Ticket#seq} (1..N), which the usage report carries so the hub counts every use once.
 *
 * <p>Replay cache: every used jti is kept until its ticket's {@code exp + 30 s} has passed on both clocks, and only then
 * purged (in expiry order): on the monotonic clock, counted from its first use, so a forward step of the wall clock
 * does not sweep it, and on the wall clock, so a clock set back keeps it while the ticket could pass the expiry check
 * again (the hub's server/sealing/replay.go does the same for sealed requests). A live jti is <b>never</b> evicted early: when {@link #DEFAULT_MAX_SEEN} live jtis are held, new tickets are
 * refused ({@link Rejected#capacity}, 503 {@code too_many_outstanding_tickets}) until some expire. Ticket lifetime is
 * capped at {@link #MAX_LIFETIME_MS} for single-use tickets (the hub issues {@code exp = iat + 60}), so an entry lives
 * at most about 2 minutes and the bound holds for ~165 tickets/s sustained; a multi-use ticket may live up to
 * {@link #MAX_MULTI_LIFETIME_MS}, and since it stands for up to N runs it needs far fewer entries. Thread-safe.
 */
public final class TicketVerifier {
    /** Allowed clock difference between hub and node. */
    public static final long SKEW_MS = 30_000;
    /** Most jtis remembered at once (oldest dropped first; expired ones are dropped as they are met). */
    public static final int DEFAULT_MAX_SEEN = 20_000;
    /** Longest accepted ticket string (a ticket is a few hundred bytes). */
    public static final int MAX_TOKEN = 4096;
    /** Longest ticket lifetime accepted (exp - iat; the hub issues 60 s), so the replay window stays bounded. */
    public static final long MAX_LIFETIME_MS = 60_000;
    /** Longest lifetime of a multi-use ticket ({@code uses} > 1). */
    public static final long MAX_MULTI_LIFETIME_MS = 10 * 60_000;
    /** Most uses one ticket may grant. */
    public static final int MAX_USES = 10_000;

    private static final Pattern PART = Pattern.compile("[A-Za-z0-9_-]+={0,2}");

    /** Why a ticket was refused (the message is safe to return to the caller; it never echoes the ticket). */
    public static final class Rejected extends Exception {
        /** True when the ticket may be fine but the replay cache is full of live jtis (answer 503, retry shortly). */
        public final boolean capacity;
        /** True when the ticket is fine but the use receipt is missing or wrong (401 {@code invalid_receipt}). */
        public final boolean receipt;
        public Rejected(String msg) { this(msg, false, false); }
        Rejected(String msg, boolean capacity) { this(msg, capacity, false); }
        Rejected(String msg, boolean capacity, boolean receipt) { super(msg); this.capacity = capacity; this.receipt = receipt; }

        static Rejected receipt(String msg) { return new Rejected(msg, false, true); }
    }

    /** An accepted ticket. */
    public static final class Ticket {
        public final String kid, sub, cn, node, model, ver, jti;
        public final long iat, exp;
        /** Uses the ticket grants (1 = single-use) and which use this is (1..uses; 0 = checked, not consumed yet). */
        public final int uses, seq;
        /** Receipt public key (32 bytes) of a priced ticket, or null: then every use needs a valid X-Use-Receipt. */
        public final byte[] rpk;

        Ticket(String kid, String sub, String cn, String node, String model, String ver, String jti, long iat, long exp, int uses, int seq,
               byte[] rpk) {
            this.kid = kid; this.sub = sub; this.cn = cn; this.node = node; this.model = model; this.ver = ver; this.jti = jti;
            this.iat = iat; this.exp = exp; this.uses = uses; this.seq = seq; this.rpk = rpk;
        }

        /** The client key belongs to another owner ({@code "otherOwner"}, docs/REVOCATION.md): subject to the max-age rule. */
        public Boolean otherOwner; // null: the ticket did not say
        Ticket withSeq(int s) { Ticket t = new Ticket(kid, sub, cn, node, model, ver, jti, iat, exp, uses, s, rpk); t.otherOwner = otherOwner; return t; }
    }

    private final Clock clock;
    /** Monotonic clock for the replay cache's expiry; never compared with ticket times. */
    private final Clock mono;
    private final Supplier<String> nodeName;
    private volatile Map<String, byte[]> keys = Collections.emptyMap();
    /** jti → {wall expiry ms (exp), uses so far, monotonic purge time ms}. Guarded by itself. */
    private final java.util.HashMap<String, long[]> seen = new java.util.HashMap<>();
    /** The same entries ordered by monotonic purge time. Guarded by {@code seen}. */
    private final java.util.PriorityQueue<Object[]> byExpiry = new java.util.PriorityQueue<>((a, b) -> Long.compare((Long) a[0], (Long) b[0]));
    private final int maxSeen;

    /**
     * @param clock    the wall clock (Unix ms): ticket times are compared with it
     * @param nodeName this node's name as the hub knows it (the welcome's {@code node}, else gateway.conf's name)
     */
    public TicketVerifier(Clock clock, Supplier<String> nodeName) { this(clock, Clock.SYSTEM, nodeName, DEFAULT_MAX_SEEN); }

    /** As above with a replay-cache capacity (tests). */
    public TicketVerifier(Clock clock, Supplier<String> nodeName, int maxSeen) { this(clock, Clock.SYSTEM, nodeName, maxSeen); }

    /** @param mono a monotonic clock (ms, any origin) for the replay cache's expiry; on Android elapsedRealtime. */
    public TicketVerifier(Clock clock, Clock mono, Supplier<String> nodeName) { this(clock, mono, nodeName, DEFAULT_MAX_SEEN); }

    /** As above with a replay-cache capacity (tests). */
    public TicketVerifier(Clock clock, Clock mono, Supplier<String> nodeName, int maxSeen) {
        this.clock = clock; this.mono = mono; this.nodeName = nodeName; this.maxSeen = Math.max(1, maxSeen);
    }

    /** Used jtis currently remembered. */
    public int seenCount() { synchronized (seen) { purge(clock.nowMs()); return seen.size(); } }

    /**
     * Lock on {@code seen} held: drops jtis whose ticket can no longer pass the expiry check ({@code now ≤ exp + 30 s})
     * on either clock. An entry whose monotonic time is up while the wall clock is still behind is kept for the wall
     * time it has left.
     */
    private void purge(long now) {
        long el = mono.nowMs();
        Object[] e;
        while ((e = byExpiry.peek()) != null && el >= (Long) e[0]) {
            byExpiry.poll();
            long[] cur = seen.get((String) e[1]);
            if (cur == null || cur[2] != (Long) e[0]) continue; // superseded
            long left = cur[0] + SKEW_MS + 1 - now;
            if (left > 0) {
                cur[2] = el + left;
                byExpiry.add(new Object[]{cur[2], e[1]});
                continue;
            }
            seen.remove((String) e[1]);
        }
    }

    /** Replaces the trusted ticket keys (keyId → 32-byte Ed25519 public key). Only call with keys from the hub link. */
    public void setKeys(Map<String, byte[]> k) {
        Map<String, byte[]> copy = new LinkedHashMap<>();
        if (k != null) for (Map.Entry<String, byte[]> e : k.entrySet())
            if (e.getKey() != null && e.getValue() != null && e.getValue().length == Ed25519.PUBLIC_KEY_SIZE) copy.put(e.getKey(), e.getValue().clone());
        keys = Collections.unmodifiableMap(copy);
    }

    public int keyCount() { return keys.size(); }

    /**
     * Ticket keys from a hub {@code welcome}: {@code "tickets": {"keyId","publicKey"}} and/or
     * {@code "ticketKeys": [{"keyId","publicKey"}, …]} ({@code publicKey}: base64 of 32 bytes). Malformed entries are
     * skipped. Null when the welcome carries neither field.
     */
    public static Map<String, byte[]> keysFromWelcome(JSONObject welcome) {
        if (welcome == null || (!welcome.has("tickets") && !welcome.has("ticketKeys"))) return null;
        Map<String, byte[]> out = new LinkedHashMap<>();
        add(out, welcome.optJSONObject("tickets"));
        JSONArray a = welcome.optJSONArray("ticketKeys");
        if (a != null) for (int i = 0; i < a.length() && i < 16; i++) add(out, a.optJSONObject(i));
        return out;
    }

    private static void add(Map<String, byte[]> out, JSONObject k) {
        if (k == null) return;
        String id = k.optString("keyId", "");
        byte[] pk = Ed25519.decode(k.optString("publicKey", null));
        if (!id.isEmpty() && id.length() <= 64 && pk != null && pk.length == Ed25519.PUBLIC_KEY_SIZE) out.put(id, pk);
    }

    /**
     * Verifies {@code token} for a run of {@code modelId} (whose installed version is {@code installedVersion}, or
     * null when not installed) and consumes its jti. Throws {@link Rejected} for anything wrong.
     */
    public Ticket verify(String token, String modelId, String installedVersion) throws Rejected {
        return consume(check(token, modelId, installedVersion), 0);
    }

    /**
     * Every check of {@link #verify} except consuming a use (it does refuse a ticket that is already used up). The
     * returned ticket has {@code seq} 0; call {@link #consume} once the request is accepted (for a priced ticket:
     * after its receipt verified over the received body).
     */
    public Ticket check(String token, String modelId, String installedVersion) throws Rejected {
        if (token == null || token.isEmpty()) throw new Rejected("missing ticket");
        if (token.length() > MAX_TOKEN) throw new Rejected("ticket too long");
        int dot = token.indexOf('.');
        if (dot <= 0 || dot != token.lastIndexOf('.') || dot == token.length() - 1) throw new Rejected("malformed ticket");
        String p64 = token.substring(0, dot), s64 = token.substring(dot + 1);
        if (!PART.matcher(p64).matches() || !PART.matcher(s64).matches()) throw new Rejected("malformed ticket");
        byte[] payload, sig;
        try {
            payload = Base64.getUrlDecoder().decode(p64);
            sig = Base64.getUrlDecoder().decode(s64);
        } catch (IllegalArgumentException e) { throw new Rejected("malformed ticket"); }
        JSONObject o;
        try { o = new JSONObject(new String(payload, StandardCharsets.UTF_8)); }
        catch (JSONException e) { throw new Rejected("malformed ticket payload"); }
        if (o.optInt("v", 0) != 1 || !(o.opt("v") instanceof Number)) throw new Rejected("unsupported ticket version");
        String kid = str(o, "kid");
        byte[] key = kid == null ? null : keys.get(kid);
        if (key == null) throw new Rejected("unknown ticket key");
        if (!Ed25519.verify(key, payload, sig)) throw new Rejected("bad ticket signature");

        String sub = str(o, "sub"), node = str(o, "node"), model = str(o, "model"), jti = str(o, "jti");
        if (sub == null || node == null || model == null || jti == null || jti.length() > 128) throw new Rejected("incomplete ticket");
        if (!(o.opt("iat") instanceof Number) || !(o.opt("exp") instanceof Number)) throw new Rejected("incomplete ticket");
        long iat = o.optLong("iat"), exp = o.optLong("exp"), now = clock.nowMs();
        long iatMs = iat * 1000, expMs = exp * 1000;
        Object u = o.opt("uses");
        if (u != null && (!(u instanceof Number) || ((Number) u).doubleValue() != ((Number) u).intValue()
                || ((Number) u).intValue() < 1 || ((Number) u).intValue() > MAX_USES)) throw new Rejected("ticket uses out of range");
        int uses = u == null ? 1 : ((Number) u).intValue();
        if (expMs <= iatMs || expMs - iatMs > (uses > 1 ? MAX_MULTI_LIFETIME_MS : MAX_LIFETIME_MS)) throw new Rejected("ticket lifetime out of range");
        if (iatMs > now + SKEW_MS) throw new Rejected("ticket not valid yet");
        if (now > expMs + SKEW_MS) throw new Rejected("ticket expired");     // valid while now ≤ exp + 30 s
        String self = nodeName.get();
        if (self == null || !self.equals(node)) throw new Rejected("ticket is for another node");
        if (!model.equals(modelId)) throw new Rejected("ticket is for another model");
        String ver = o.has("ver") && !o.isNull("ver") ? String.valueOf(o.opt("ver")) : null;
        if (ver != null && installedVersion != null && !ver.equals(installedVersion)) throw new Rejected("ticket is for another model version");
        byte[] rpk = null;
        if (o.has("rpk")) {
            rpk = Ed25519.decode(o.optString("rpk", null));
            if (rpk == null || rpk.length != Ed25519.PUBLIC_KEY_SIZE) throw new Rejected("bad ticket rpk");
        }
        synchronized (seen) {
            purge(now);
            long[] e = seen.get(jti);
            if (e != null && e[1] >= uses) throw new Rejected(uses == 1 ? "ticket already used" : "ticket used up");
        }
        Ticket t = new Ticket(kid, sub, str(o, "cn"), node, model, ver, jti, iat, exp, uses, 0, rpk);
        t.otherOwner = o.has("otherOwner") ? o.optBoolean("otherOwner", true) : null;
        return t;
    }

    /** Uses of {@code jti} served so far (0 when unknown or expired). */
    public int served(String jti) {
        synchronized (seen) {
            purge(clock.nowMs());
            long[] e = seen.get(jti);
            return e == null ? 0 : (int) e[1];
        }
    }

    /**
     * Consumes the next use of a {@link #check checked} ticket and returns it with its {@code seq}. With
     * {@code expectSeq} > 0 (a receipt's seq) that must be exactly the next use, atomically, else
     * {@link Rejected#receipt}; the use is not consumed then.
     */
    public Ticket consume(Ticket t, int expectSeq) throws Rejected {
        long now = clock.nowMs(), expMs = t.exp * 1000;
        if (now > expMs + SKEW_MS) throw new Rejected("ticket expired");
        synchronized (seen) {
            purge(now);
            long[] e = seen.get(t.jti);
            long next = e == null ? 1 : e[1] + 1;
            if (next > t.uses) throw new Rejected(t.uses == 1 ? "ticket already used" : "ticket used up");
            if (expectSeq > 0 && expectSeq != next)
                throw Rejected.receipt("receipt seq " + expectSeq + " is not the next use of this ticket (" + next + ")");
            if (e == null) {
                if (seen.size() >= maxSeen) throw new Rejected("too many outstanding tickets on this node, retry shortly", true);
                long until = mono.nowMs() + (expMs + SKEW_MS + 1 - now); // exp + 30 s, as time left from now
                seen.put(t.jti, new long[]{expMs, 1, until});
                byExpiry.add(new Object[]{until, t.jti});
            } else {
                e[1]++;
            }
            return t.withSeq((int) next);
        }
    }

    private static String str(JSONObject o, String k) {
        Object v = o.opt(k);
        return v instanceof String && !((String) v).isEmpty() ? (String) v : null;
    }
}
