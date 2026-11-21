// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.Base64;
import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.regex.Pattern;

/**
 * Signed trust updates (docs/RECIPES.md, "Rotating the publisher key with a trust update"): a publisher key this node
 * already trusts adds or removes publisher keys, so the node moves to a new key without being paired again. The same
 * rules as the hub's {@code server/internal/trustupdate} and the Linux node's {@code internal/trust}; the shared
 * vector {@code trust-update-vector.json} proves the three agree.
 *
 * <pre>{"type":"trustUpdate","schema":1,"serial":2,"prev":1,"notBefore":"…Z","notAfter":"…Z",
 *  "add":[{"keyId","publicKey","name"}],"remove":["&lt;keyId&gt;"],"threshold":1,"note":"…",
 *  "signatures":[{"keyId","sig"}]}</pre>
 *
 * Every signature covers the canonical JSON of the document without {@code "signatures"}. A node applies an update
 * when its serial is above the node's, its prev is the node's serial (a node that never applied one accepts any
 * prev), it is inside [notBefore, notAfter) (notBefore with 5 minutes of clock skew), and at least threshold
 * distinct keys the node trusts <i>before</i> the update signed it: a key the update adds never counts.
 */
public final class TrustUpdate {
    public static final String TYPE = "trustUpdate", SIG_FIELD = "signatures";
    public static final int MAX_KEYS = 32, MAX_NAME = 64, MAX_NOTE = 500;
    public static final long MAX_SERIAL = 1L << 53, CLOCK_SKEW_MS = 5 * 60_000L;
    private static final Pattern KEY_ID = Pattern.compile("[0-9a-f]{16}"),
            TIME = Pattern.compile("\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}Z");
    private static final Set<String> TOP = Set.of("type", "schema", "serial", "prev", "notBefore", "notAfter", "add", "remove",
            "threshold", "note", SIG_FIELD);

    /** Why an update was refused; {@link #code} is stable (invalid, stale, gap, not_yet, expired, unsigned, bad_signature, untrusted, self_signed, threshold, empty). */
    public static final class RefusedException extends Exception {
        public final String code;
        public RefusedException(String code, String msg) { super(msg); this.code = code; }
    }

    /** A trusted publisher key. */
    public static final class Key {
        public final String keyId, publicKey, name;
        public Key(String keyId, String publicKey, String name) { this.keyId = keyId; this.publicKey = publicKey; this.name = name == null ? "" : name; }
    }

    /** What the node trusts: its keys, the last applied serial (0: none), the threshold (0 means 1). Immutable. */
    public static final class State {
        public final List<Key> keys;
        public final long serial;
        public final int threshold;
        public State(List<Key> keys, long serial, int threshold) {
            this.keys = Collections.unmodifiableList(new ArrayList<>(keys)); this.serial = serial; this.threshold = threshold;
        }
        public List<String> keyIds() {
            List<String> out = new ArrayList<>();
            for (Key k : keys) out.add(k.keyId);
            return out;
        }
    }

    /** One applied update: who signed it, what it added and removed. */
    public static final class Change {
        public final long serial;
        public final List<String> signers, added, removed;
        Change(long serial, List<String> signers, List<String> added, List<String> removed) {
            this.serial = serial; this.signers = signers; this.added = added; this.removed = removed;
        }
    }

    public final long serial, prev, notBeforeMs, notAfterMs;
    public final List<Key> add;
    public final List<String> remove;
    public final int threshold; // 0: unchanged
    public final String note;
    private final List<String[]> signatures; // {keyId, sig}
    private final Map<String, Object> doc;

    private TrustUpdate(Map<String, Object> doc, long serial, long prev, long nb, long na, List<Key> add, List<String> remove, int threshold,
                        String note, List<String[]> sigs) {
        this.doc = doc; this.serial = serial; this.prev = prev; this.notBeforeMs = nb; this.notAfterMs = na; this.add = add; this.remove = remove;
        this.threshold = threshold; this.note = note; this.signatures = sigs;
    }

    private static RefusedException invalid(String msg) { return new RefusedException("invalid", "invalid trust update: " + msg); }

    public static TrustUpdate parse(String json) throws RefusedException {
        try { return of(CanonicalJson.parseObject(json)); }
        catch (CanonicalJson.JsonException e) { throw invalid(e.getMessage()); }
    }

    /** Validates a parsed document's structure (not its signatures). */
    @SuppressWarnings("unchecked")
    public static TrustUpdate of(Map<String, Object> doc) throws RefusedException {
        for (String k : doc.keySet()) if (!TOP.contains(k)) throw invalid("unknown field \"" + k + "\"");
        if (!TYPE.equals(doc.get("type"))) throw invalid("type must be \"trustUpdate\"");
        Long schema = integer(doc.get("schema"));
        if (schema == null || schema != 1) throw invalid("schema must be 1");
        Long serial = integer(doc.get("serial")), prev = integer(doc.get("prev"));
        if (serial == null || serial < 1) throw invalid("serial must be an integer ≥ 1");
        if (prev == null || prev < 0 || prev >= serial) throw invalid("prev must be an integer, 0 ≤ prev < serial");
        long nb = time(doc, "notBefore"), na = time(doc, "notAfter");
        if (nb >= na) throw invalid("notBefore must be before notAfter");
        Set<String> seen = new HashSet<>();
        List<Key> add = new ArrayList<>();
        if (doc.containsKey("add")) {
            if (!(doc.get("add") instanceof List) || ((List<?>) doc.get("add")).size() > MAX_KEYS) throw invalid("add must be a list of at most " + MAX_KEYS + " keys");
            List<?> l = (List<?>) doc.get("add");
            for (int i = 0; i < l.size(); i++) {
                Key k = key(l.get(i), "add[" + i + "]");
                if (!seen.add(k.keyId)) throw invalid("add[" + i + "]: key " + k.keyId + " listed twice");
                add.add(k);
            }
        }
        List<String> remove = new ArrayList<>();
        if (doc.containsKey("remove")) {
            if (!(doc.get("remove") instanceof List) || ((List<?>) doc.get("remove")).size() > MAX_KEYS) throw invalid("remove must be a list of at most " + MAX_KEYS + " keyIds");
            List<?> l = (List<?>) doc.get("remove");
            for (int i = 0; i < l.size(); i++) {
                Object o = l.get(i);
                if (!(o instanceof String) || !KEY_ID.matcher((String) o).matches()) throw invalid("remove[" + i + "]: want a keyId (16 lowercase hex)");
                if (seen.contains(o)) throw invalid("remove[" + i + "]: key " + o + " is also added");
                if (remove.contains(o)) throw invalid("remove[" + i + "]: key " + o + " listed twice");
                remove.add((String) o);
            }
        }
        int threshold = 0;
        if (doc.containsKey("threshold")) {
            Long t = integer(doc.get("threshold"));
            if (t == null || t < 1 || t > MAX_KEYS) throw invalid("threshold must be an integer 1.." + MAX_KEYS);
            threshold = (int) (long) t;
        }
        if (add.isEmpty() && remove.isEmpty() && threshold == 0) throw invalid("nothing to do: add, remove or threshold is required");
        String note = "";
        if (doc.containsKey("note")) {
            if (!(doc.get("note") instanceof String) || ((String) doc.get("note")).codePointCount(0, ((String) doc.get("note")).length()) > MAX_NOTE)
                throw invalid("note must be a string of at most " + MAX_NOTE + " characters");
            note = (String) doc.get("note");
        }
        List<String[]> sigs = new ArrayList<>();
        if (doc.containsKey(SIG_FIELD)) {
            if (!(doc.get(SIG_FIELD) instanceof List) || ((List<?>) doc.get(SIG_FIELD)).size() > MAX_KEYS) throw invalid("signatures must be a list of at most " + MAX_KEYS + " {keyId, sig}");
            List<?> l = (List<?>) doc.get(SIG_FIELD);
            Set<String> ids = new HashSet<>();
            for (int i = 0; i < l.size(); i++) {
                Object o = l.get(i);
                Map<String, Object> m = o instanceof Map ? (Map<String, Object>) o : null;
                Object kid = m == null ? null : m.get("keyId"), sig = m == null ? null : m.get("sig");
                if (m == null || m.size() != 2 || !(kid instanceof String) || !KEY_ID.matcher((String) kid).matches() || !(sig instanceof String) || ((String) sig).isEmpty())
                    throw invalid("signatures[" + i + "]: want {\"keyId\": <16 lowercase hex>, \"sig\": <base64>}");
                if (!ids.add((String) kid)) throw invalid("signatures[" + i + "]: key " + kid + " signed twice");
                sigs.add(new String[]{(String) kid, (String) sig});
            }
        }
        return new TrustUpdate(doc, serial, prev, nb, na, add, remove, threshold, note, sigs);
    }

    @SuppressWarnings("unchecked")
    private static Key key(Object o, String at) throws RefusedException {
        if (!(o instanceof Map)) throw invalid(at + ": want {\"keyId\", \"publicKey\", \"name\"}");
        Map<String, Object> m = (Map<String, Object>) o;
        for (String k : m.keySet()) if (!k.equals("keyId") && !k.equals("publicKey") && !k.equals("name")) throw invalid(at + ": unknown field \"" + k + "\"");
        Object kid = m.get("keyId"), pk = m.get("publicKey"), name = m.get("name");
        byte[] raw = pk instanceof String ? Ed25519.decode((String) pk) : null;
        if (raw == null || raw.length != Ed25519.PUBLIC_KEY_SIZE || !pk.equals(Base64.getEncoder().encodeToString(raw)))
            throw invalid(at + ".publicKey: want standard base64 of a 32-byte Ed25519 key");
        String id = Ed25519.keyId(raw);
        if (!id.equals(kid)) throw invalid(at + ": keyId \"" + kid + "\" does not match the public key (its id is " + id + ")");
        if (name != null && (!(name instanceof String) || ((String) name).codePointCount(0, ((String) name).length()) > MAX_NAME))
            throw invalid(at + ".name: a string of at most " + MAX_NAME + " characters");
        return new Key(id, (String) pk, (String) name);
    }

    private static Long integer(Object o) {
        if (!(o instanceof CanonicalJson.Num) && !(o instanceof Number)) return null;
        try {
            BigDecimal d = new BigDecimal(o.toString());
            if (d.signum() != 0 && d.stripTrailingZeros().scale() > 0) return null;
            if (d.abs().compareTo(BigDecimal.valueOf(MAX_SERIAL)) > 0) return null;
            return d.longValueExact();
        } catch (NumberFormatException | ArithmeticException e) { return null; }
    }

    private static long time(Map<String, Object> doc, String k) throws RefusedException {
        Object o = doc.get(k);
        if (!(o instanceof String) || !TIME.matcher((String) o).matches()) throw invalid(k + " must be a UTC time like 2026-11-19T12:00:00Z");
        try { return Instant.parse((String) o).toEpochMilli(); }
        catch (DateTimeParseException e) { throw invalid(k + ": " + e.getMessage()); }
    }

    /** The bytes every signature covers: the canonical UTF-8 of the document without {@code "signatures"}. */
    public static byte[] signedBytes(Map<String, Object> doc) {
        Map<String, Object> rest = new LinkedHashMap<>(doc);
        rest.remove(SIG_FIELD);
        return CanonicalJson.write(rest).getBytes(StandardCharsets.UTF_8);
    }

    /** The whole document in canonical form. */
    public String canonical() { return CanonicalJson.write(doc); }

    /** KeyIds in {@code trusted} whose signatures verify; a trusted key's bad signature is an error, others are ignored. */
    List<String> signers(Map<String, byte[]> trusted) throws RefusedException {
        if (signatures.isEmpty()) throw new RefusedException("unsigned", "trust update is not signed");
        byte[] msg = signedBytes(doc);
        List<String> ok = new ArrayList<>();
        for (String[] s : signatures) {
            byte[] pk = trusted.get(s[0]);
            if (pk == null) continue;
            byte[] sig;
            try { sig = Base64.getDecoder().decode(s[1]); } catch (IllegalArgumentException e) { sig = null; }
            if (sig == null || !Ed25519.verify(pk, msg, sig))
                throw new RefusedException("bad_signature", "trust update signature does not verify (tampered, or signed with another key) (key " + s[0] + ")");
            ok.add(s[0]);
        }
        return ok;
    }

    /** Checks this update against {@code st} at {@code nowMs}; returns the new state and the change ({@code st} is unchanged). */
    public Map.Entry<State, Change> apply(State st, long nowMs) throws RefusedException {
        if (serial <= st.serial) throw new RefusedException("stale", "trust update " + serial + " is not newer than the applied one (" + st.serial + "): replay or rollback");
        if (st.serial > 0 && prev != st.serial) throw new RefusedException("gap", "trust update " + serial + " follows " + prev + ", the node applied " + st.serial);
        if (nowMs + CLOCK_SKEW_MS < notBeforeMs) throw new RefusedException("not_yet", "trust update is not valid yet (notBefore " + doc.get("notBefore") + ")");
        if (nowMs >= notAfterMs) throw new RefusedException("expired", "trust update has expired (notAfter " + doc.get("notAfter") + ")");
        Map<String, byte[]> trusted = new HashMap<>();
        for (Key k : st.keys) {
            byte[] raw = Ed25519.decode(k.publicKey);
            if (raw != null && raw.length == Ed25519.PUBLIC_KEY_SIZE) trusted.put(Ed25519.keyId(raw), raw);
        }
        List<String> signers = signers(trusted);
        int need = Math.max(st.threshold, 1);
        if (signers.size() < need) {
            if (signers.isEmpty()) {
                for (String[] s : signatures) for (Key a : add)
                    if (a.keyId.equals(s[0])) throw new RefusedException("self_signed", "trust update is signed only by a key it adds");
                List<String> by = new ArrayList<>();
                for (String[] s : signatures) by.add(s[0]);
                throw new RefusedException("untrusted", "trust update is not signed by a trusted publisher key: signed by " + String.join(", ", by)
                        + ", trusted " + String.join(", ", st.keyIds()));
            }
            throw new RefusedException("threshold", "trust update has " + signers.size() + " of " + need + " trusted signatures");
        }
        List<Key> next = new ArrayList<>();
        List<String> added = new ArrayList<>(), removed = new ArrayList<>();
        for (Key k : st.keys) {
            if (remove.contains(k.keyId)) removed.add(k.keyId);
            else next.add(k);
        }
        for (Key a : add) {
            boolean dup = false;
            for (int i = 0; i < next.size(); i++)
                if (next.get(i).keyId.equals(a.keyId)) { next.set(i, new Key(a.keyId, next.get(i).publicKey, a.name)); dup = true; }
            if (!dup) { next.add(a); added.add(a.keyId); }
        }
        if (next.isEmpty()) throw new RefusedException("empty", "trust update would leave no trusted publisher key");
        if (next.size() > MAX_KEYS) throw invalid("more than " + MAX_KEYS + " trusted keys");
        int t = threshold > 0 ? threshold : need;
        if (t > next.size()) throw new RefusedException("threshold", "threshold " + t + " with " + next.size() + " keys");
        return Map.entry(new State(next, serial, t == 1 ? 0 : t), new Change(serial, signers, added, removed));
    }

    /** What {@link #applyChain} did with one update: {@code change} when applied, else {@code error}. */
    public static final class Outcome {
        public final long serial;
        public final Change change;
        public final RefusedException error;
        Outcome(long serial, Change change, RefusedException error) { this.serial = serial; this.change = change; this.error = error; }
    }

    /** The result of a chain: the final state and one outcome per update newer than the starting serial. */
    public static final class ChainResult {
        public final State state;
        public final List<Outcome> outcomes;
        ChainResult(State state, List<Outcome> outcomes) { this.state = state; this.outcomes = outcomes; }
    }

    /** Applies the updates (any order; sorted by serial) that are newer than {@code st}, one after another. */
    public static ChainResult applyChain(State st, List<TrustUpdate> updates, long nowMs) {
        List<TrustUpdate> sorted = new ArrayList<>(updates);
        sorted.sort((a, b) -> Long.compare(a.serial, b.serial));
        List<Outcome> out = new ArrayList<>();
        for (TrustUpdate u : sorted) {
            if (u.serial <= st.serial) continue;
            try {
                Map.Entry<State, Change> r = u.apply(st, nowMs);
                st = r.getKey();
                out.add(new Outcome(u.serial, r.getValue(), null));
            } catch (RefusedException e) { out.add(new Outcome(u.serial, null, e)); }
        }
        return new ChainResult(st, out);
    }
}
