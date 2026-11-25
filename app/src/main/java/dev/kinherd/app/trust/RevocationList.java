// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.trust;

import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.regex.Pattern;

/**
 * A signed revocation list (docs/REVOCATION.md): the packages and recipes nobody may serve any more, signed by a
 * publisher key like a manifest ({@code "signature": {"keyId", "sig"}} over the canonical JSON of the rest, checked
 * with {@link TrustedPublishers#verify}). Read strictly, as the hub ({@code server/internal/revocation}) and the Linux
 * node do; the shared vector {@code revocations-vector.json} proves the three agree. Immutable.
 */
public final class RevocationList {
    public static final String TYPE = "revocations", ANY = "*";
    public static final int MAX_BYTES = 64 * 1024, MAX_ENTRIES = 256;
    public static final long MAX_VALIDITY_MS = 31L * 24 * 3600_000, CLOCK_SKEW_MS = 5 * 60_000;
    private static final long MAX_SERIAL = 1L << 53;
    private static final Pattern ID = Pattern.compile("[A-Za-z0-9][A-Za-z0-9._-]{0,63}"), VERSION = Pattern.compile("[A-Za-z0-9][A-Za-z0-9._+-]{0,63}"),
            SHA = Pattern.compile("[0-9a-f]{64}"), KEY_ID = Pattern.compile("[0-9a-f]{16}"),
            TIME = Pattern.compile("\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}Z");
    private static final Set<String> TOP = Set.of("type", "schema", "serial", "issuedAt", "notAfter", "packages", "recipes", "note", "signature"),
            PKG = Set.of("id", "version", "manifestSha256"), REC = Set.of("id", "version");

    /** Why a list was refused: {@link #code} is invalid, untrusted, badSignature, expired, notYet or stale. */
    public static final class RefusedException extends Exception {
        public final String code;
        public RefusedException(String code, String msg) { super(msg); this.code = code; }
    }

    /** A revoked package: id, a version or "*", and optionally one manifest's SHA-256 ("" = any). */
    public static final class Package {
        public final String id, version, manifestSha256;
        Package(String id, String version, String sha) { this.id = id; this.version = version; this.manifestSha256 = sha; }
    }

    /** A revoked recipe: id and a version (0 = every version). */
    public static final class Recipe {
        public final String id;
        public final long version;
        Recipe(String id, long version) { this.id = id; this.version = version; }
    }

    public final long serial, issuedAtMs, notAfterMs;
    public final List<Package> packages;
    public final List<Recipe> recipes;
    public final String note;
    /** The document as received, and its canonical text (what is stored). */
    public final Map<String, Object> doc;

    private RevocationList(long serial, long issuedAtMs, long notAfterMs, List<Package> packages, List<Recipe> recipes, String note, Map<String, Object> doc) {
        this.serial = serial; this.issuedAtMs = issuedAtMs; this.notAfterMs = notAfterMs; this.note = note; this.doc = doc;
        this.packages = Collections.unmodifiableList(packages);
        this.recipes = Collections.unmodifiableList(recipes);
    }

    private static RefusedException invalid(String msg) { return new RefusedException("invalid", "invalid revocation list: " + msg); }

    public static RevocationList parse(String text) throws RefusedException {
        if (text == null || text.getBytes(StandardCharsets.UTF_8).length > MAX_BYTES) throw invalid("larger than " + MAX_BYTES + " bytes");
        try { return of(CanonicalJson.parseObject(text)); }
        catch (CanonicalJson.JsonException e) { throw invalid(e.getMessage()); }
    }

    public static RevocationList of(Map<String, Object> doc) throws RefusedException {
        for (String k : doc.keySet()) if (!TOP.contains(k)) throw invalid("unknown field \"" + k + "\"");
        if (!TYPE.equals(doc.get("type"))) throw invalid("type must be \"revocations\"");
        Long schema = integer(doc.get("schema"));
        if (schema == null || schema != 1) throw invalid("schema must be 1");
        Long serial = integer(doc.get("serial"));
        if (serial == null || serial < 1) throw invalid("serial must be an integer ≥ 1");
        long issued = time(doc, "issuedAt"), notAfter = time(doc, "notAfter");
        if (issued >= notAfter || notAfter - issued > MAX_VALIDITY_MS) throw invalid("issuedAt must be before notAfter, at most 31 days");
        List<Package> pkgs = new ArrayList<>();
        for (Map<?, ?> m : entries(doc, "packages")) {
            for (Object k : m.keySet()) if (!PKG.contains(k)) throw invalid("packages: unknown field \"" + k + "\"");
            Object id = m.get("id"), v = m.get("version"), sha = m.get("manifestSha256");
            if (!(id instanceof String) || !ID.matcher((String) id).matches()) throw invalid("packages: bad id");
            if (!(v instanceof String) || !(ANY.equals(v) || VERSION.matcher((String) v).matches())) throw invalid("packages: bad version");
            if (m.containsKey("manifestSha256") && (!(sha instanceof String) || !SHA.matcher((String) sha).matches()))
                throw invalid("packages: manifestSha256 must be 64 lowercase hex");
            pkgs.add(new Package((String) id, (String) v, sha instanceof String ? (String) sha : ""));
        }
        List<Recipe> recs = new ArrayList<>();
        for (Map<?, ?> m : entries(doc, "recipes")) {
            for (Object k : m.keySet()) if (!REC.contains(k)) throw invalid("recipes: unknown field \"" + k + "\"");
            Object id = m.get("id");
            if (!(id instanceof String) || !ID.matcher((String) id).matches()) throw invalid("recipes: bad id");
            long v = 0;
            if (!ANY.equals(m.get("version"))) {
                Long n = integer(m.get("version"));
                if (n == null || n < 1) throw invalid("recipes: version must be an integer ≥ 1 or \"*\"");
                v = n;
            }
            recs.add(new Recipe((String) id, v));
        }
        String note = "";
        if (doc.containsKey("note")) {
            Object n = doc.get("note");
            if (!(n instanceof String) || ((String) n).codePointCount(0, ((String) n).length()) > 500) throw invalid("note must be a string of at most 500 characters");
            note = (String) n;
        }
        if (doc.containsKey("signature")) {
            Object s = doc.get("signature");
            Map<?, ?> m = s instanceof Map ? (Map<?, ?>) s : null;
            if (m == null || m.size() != 2 || !(m.get("keyId") instanceof String) || !KEY_ID.matcher((String) m.get("keyId")).matches()
                    || !(m.get("sig") instanceof String) || ((String) m.get("sig")).isEmpty())
                throw invalid("signature: want {\"keyId\": <16 lowercase hex>, \"sig\": <base64>}");
        }
        return new RevocationList(serial, issued, notAfter, pkgs, recs, note, doc);
    }

    private static List<Map<?, ?>> entries(Map<String, Object> doc, String k) throws RefusedException {
        List<Map<?, ?>> out = new ArrayList<>();
        if (!doc.containsKey(k)) return out;
        Object v = doc.get(k);
        if (!(v instanceof List) || ((List<?>) v).size() > MAX_ENTRIES) throw invalid(k + " must be a list of at most " + MAX_ENTRIES + " entries");
        for (Object e : (List<?>) v) {
            if (!(e instanceof Map)) throw invalid(k + ": every entry must be an object");
            out.add((Map<?, ?>) e);
        }
        return out;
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
        if (!(o instanceof String) || !TIME.matcher((String) o).matches()) throw invalid(k + " must be a UTC time like 2026-11-26T12:00:00Z");
        try { return Instant.parse((String) o).toEpochMilli(); }
        catch (DateTimeParseException e) { throw invalid(k + ": " + e.getMessage()); }
    }

    /** Verifies the signature against {@code trusted}; returns the signer's keyId. */
    public String verify(TrustedPublishers trusted) throws RefusedException {
        try { return trusted.verify(doc); }
        catch (TrustedPublishers.SignatureException e) {
            String m = e.getMessage();
            boolean untrusted = m.startsWith("not signed") || m.startsWith("signed by untrusted key");
            throw new RefusedException(untrusted ? "untrusted" : "badSignature", "revocation list: " + m);
        }
    }

    /** {@link #verify}, and that the list may be taken at {@code nowMs}: issued no later than now + 5 min, not expired. */
    public String check(TrustedPublishers trusted, long nowMs) throws RefusedException {
        String kid = verify(trusted);
        if (nowMs + CLOCK_SKEW_MS < issuedAtMs) throw new RefusedException("notYet", "revocation list is issued in the future (" + Instant.ofEpochMilli(issuedAtMs) + ")");
        if (expired(nowMs)) throw new RefusedException("expired", "revocation list expired at " + Instant.ofEpochMilli(notAfterMs));
        return kid;
    }

    public boolean expired(long nowMs) { return nowMs >= notAfterMs; }

    /** Whether the list names this package; a model without a manifest hash ("" or null) matches every entry for its id and version. */
    public boolean packageRevoked(String id, String version, String manifestSha256) {
        for (Package p : packages) {
            if (!p.id.equals(id) || !(ANY.equals(p.version) || p.version.equals(version))) continue;
            if (p.manifestSha256.isEmpty() || manifestSha256 == null || manifestSha256.isEmpty() || p.manifestSha256.equalsIgnoreCase(manifestSha256)) return true;
        }
        return false;
    }

    /** Whether the list names this recipe version. */
    public boolean recipeRevoked(String id, long version) {
        for (Recipe r : recipes) if (r.id.equals(id) && (r.version == 0 || r.version == version)) return true;
        return false;
    }

    /** The canonical text of the whole document (with its signature). */
    public String canonical() { return CanonicalJson.write(doc); }
}
