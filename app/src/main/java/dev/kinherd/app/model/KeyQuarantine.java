// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import dev.kinherd.app.trust.CanonicalJson;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;

/**
 * Packages signed by a publisher key this node no longer trusts (docs/MODEL_PACKAGE.md, "When a publisher key is
 * removed"). The keys the node trusted are recorded in app-internal {@code publisher-keys.json}; a key that left
 * {@code trustedPublishers} (a signed trust update from the hub, or an edited gateway.conf) becomes revoked, and
 * every package whose manifest names it is moved to {@code <models root>/.quarantine/<id>@<version>-<unix time>}
 * before the registry scans. The registry skips dot directories, so a quarantined package is never loaded again;
 * nothing deletes it. Installing the package again, signed by a trusted key, puts a fresh copy in place. A key that
 * becomes trusted again leaves the revoked list (its quarantined packages stay where they are). The record only
 * decides what is moved: whether a package loads depends on {@code trustedPublishers} alone ({@link
 * SignatureVerifier}), so a missing or corrupt record, or a failed move, never lets a removed key's package load.
 */
public final class KeyQuarantine {
    public static final String DIR = ".quarantine", INFO = "quarantine.json";
    /** A package version as the hub stores it; anything else from an unverified manifest is not used in a path. */
    static final java.util.regex.Pattern VERSION = java.util.regex.Pattern.compile("[A-Za-z0-9][A-Za-z0-9._+-]{0,63}"),
            ID = java.util.regex.Pattern.compile("[A-Za-z0-9][A-Za-z0-9._-]{0,63}");

    private KeyQuarantine() {}

    static final String KEY_REASON = "signed by a publisher key this node no longer trusts";

    /** One package in quarantine. */
    public static final class Entry {
        public final String id, version, keyId, reason;
        public final long atMs;
        public final File dir;
        Entry(String id, String version, String keyId, long atMs, File dir) { this(id, version, keyId, atMs, dir, KEY_REASON); }
        Entry(String id, String version, String keyId, long atMs, File dir, String reason) {
            this.id = id; this.version = version; this.keyId = keyId; this.atMs = atMs; this.dir = dir; this.reason = reason == null ? KEY_REASON : reason;
        }
        @Override public String toString() { return id + "@" + version + " (key " + keyId + ")"; }
    }

    /**
     * What {@link #enforce} did: the revoked keys, the packages moved now, the whole quarantine, and the package
     * directories whose move failed (id → reason; the registry must not load them).
     */
    public static final class Result {
        public final Set<String> revoked;
        public final List<Entry> moved, quarantined;
        public final List<String> errors;
        public final Map<String, String> failed;
        Result(Set<String> revoked, List<Entry> moved, List<Entry> quarantined, List<String> errors, Map<String, String> failed) {
            this.revoked = Collections.unmodifiableSet(revoked);
            this.moved = Collections.unmodifiableList(moved);
            this.quarantined = Collections.unmodifiableList(quarantined);
            this.errors = Collections.unmodifiableList(errors);
            this.failed = Collections.unmodifiableMap(failed);
        }
    }

    /**
     * Records {@code trusted} in {@code state}, works out the revoked keys and quarantines their packages in every
     * root. The first call (no record yet) revokes nothing.
     */
    public static Result enforce(File state, List<String> trusted, long nowMs, File... roots) {
        Set<String> cur = new LinkedHashSet<>();
        for (String k : trusted) cur.add(k.toLowerCase(Locale.ROOT));
        Map<String, String> revoked = new LinkedHashMap<>();
        List<String> errors = new ArrayList<>();
        JSONObject rec = read(state);
        if (rec == null && state.isFile()) { // corrupt: kept aside, a new record starts; packages are still refused by the verifier
            File bad = new File(state.getPath() + ".bad");
            errors.add("publisher-keys.json is corrupt; kept aside as " + bad.getName() + " (packages of untrusted keys are refused, not moved, this time)");
            try { Files.move(state.toPath(), bad.toPath(), StandardCopyOption.REPLACE_EXISTING); }
            catch (IOException e) { errors.add("cannot keep the corrupt publisher-keys.json aside: " + e.getMessage()); }
        }
        if (rec != null) {
            JSONObject rv = rec.optJSONObject("revoked");
            if (rv != null) for (Iterator<String> it = rv.keys(); it.hasNext(); ) { String k = it.next(); revoked.put(k, rv.optString(k)); }
            JSONArray was = rec.optJSONArray("trusted");
            if (was != null) for (int i = 0; i < was.length(); i++) {
                String k = was.optString(i, "");
                if (!k.isEmpty() && !cur.contains(k) && !revoked.containsKey(k)) revoked.put(k, Instant.ofEpochMilli(nowMs).toString());
            }
        }
        for (String k : cur) revoked.remove(k);
        try {
            JSONObject rv = new JSONObject();
            for (Map.Entry<String, String> e : revoked.entrySet()) rv.put(e.getKey(), e.getValue());
            JSONObject out = new JSONObject().put("trusted", new JSONArray(new ArrayList<>(cur)));
            if (rv.length() > 0) out.put("revoked", rv);
            write(state, out.toString(2));
        } catch (JSONException | IOException e) {
            errors.add("cannot record the trusted publisher keys: " + e.getMessage());
        }
        List<Entry> moved = new ArrayList<>();
        Map<String, String> failed = new LinkedHashMap<>();
        if (!revoked.isEmpty()) for (File root : roots) {
            File[] dirs = root == null ? null : root.listFiles(File::isDirectory);
            if (dirs == null) continue;
            Arrays.sort(dirs);
            for (File d : dirs) {
                if (d.getName().startsWith(".")) continue;
                String[] claim = claimed(d);
                if (claim[0].isEmpty() || !revoked.containsKey(claim[0])) continue;
                try { moved.add(quarantine(root, d, claim[1], claim[0], nowMs)); }
                catch (IOException e) {
                    errors.add("model " + d.getName() + " could not be moved to quarantine: " + e.getMessage());
                    failed.put(d.getName(), "signed by a removed publisher key; moving it to quarantine failed: " + e.getMessage());
                }
            }
        }
        return new Result(new LinkedHashSet<>(revoked.keySet()), moved, list(roots), errors, failed);
    }

    /**
     * Moves every package directory in the roots that {@code list} names (by directory name = id, the version its
     * manifest claims and the manifest file's SHA-256, none verified) into the quarantine with reason
     * "revoked by list serial N". Returns the moved packages, the whole quarantine and the failed moves.
     */
    public static Result enforceRevocations(dev.kinherd.app.trust.RevocationList list, long nowMs, File... roots) {
        List<Entry> moved = new ArrayList<>();
        List<String> errors = new ArrayList<>();
        Map<String, String> failed = new LinkedHashMap<>();
        String reason = "revoked by list serial " + (list == null ? 0 : list.serial);
        if (list != null) for (File root : roots) {
            File[] dirs = root == null ? null : root.listFiles(File::isDirectory);
            if (dirs == null) continue;
            Arrays.sort(dirs);
            for (File d : dirs) {
                if (d.getName().startsWith(".")) continue;
                String[] claim = claimed(d);
                if (!list.packageRevoked(d.getName(), claim[1], manifestSha256(d))) continue;
                try { moved.add(quarantine(root, d, claim[1], claim[0], nowMs, reason)); }
                catch (IOException e) {
                    errors.add("model " + d.getName() + " could not be moved to quarantine: " + e.getMessage());
                    failed.put(d.getName(), reason + "; moving it to quarantine failed: " + e.getMessage());
                }
            }
        }
        return new Result(new LinkedHashSet<>(), moved, list(roots), errors, failed);
    }

    /** SHA-256 (hex) of the manifest file in {@code dir}, "" when it cannot be read. */
    public static String manifestSha256(File dir) {
        try {
            File mf = new File(dir, ModelRegistry.MANIFEST);
            if (!mf.isFile() || mf.length() > 64 * 1024) return "";
            byte[] h = java.security.MessageDigest.getInstance("SHA-256").digest(Files.readAllBytes(mf.toPath()));
            StringBuilder b = new StringBuilder();
            for (byte x : h) b.append(String.format("%02x", x));
            return b.toString();
        } catch (IOException | java.security.NoSuchAlgorithmException e) { return ""; }
    }

    /** The keyId and version the manifest in {@code dir} claims (not verified); "" when unsigned or unreadable. */
    static String[] claimed(File dir) {
        try {
            File mf = new File(dir, ModelRegistry.MANIFEST);
            if (!mf.isFile() || mf.length() > 64 * 1024) return new String[]{"", ""};
            Map<String, Object> doc = CanonicalJson.parseObject(new String(Files.readAllBytes(mf.toPath()), StandardCharsets.UTF_8));
            Object v = doc.get("version"), s = doc.get("signature");
            Object kid = s instanceof Map ? ((Map<?, ?>) s).get("keyId") : null;
            return new String[]{kid instanceof String ? ((String) kid).trim().toLowerCase(Locale.ROOT) : "", v instanceof String ? (String) v : ""};
        } catch (IOException | CanonicalJson.JsonException | RuntimeException e) {
            return new String[]{"", ""};
        }
    }

    static Entry quarantine(File root, File dir, String version, String keyId, long nowMs) throws IOException {
        return quarantine(root, dir, version, keyId, nowMs, KEY_REASON);
    }

    static Entry quarantine(File root, File dir, String version, String keyId, long nowMs, String reason) throws IOException {
        if (!VERSION.matcher(version).matches()) version = "unknown"; // the manifest is not verified: never let it shape a path
        if (!ID.matcher(dir.getName()).matches() || !root.getCanonicalFile().equals(dir.getCanonicalFile().getParentFile()))
            throw new IOException(dir + " is not a package directory of " + root);
        File q = new File(root, DIR);
        if (!q.isDirectory() && !q.mkdirs()) throw new IOException("cannot create " + q);
        String base = dir.getName() + "@" + version + "-" + (nowMs / 1000);
        File dst = new File(q, base);
        for (int i = 2; dst.exists(); i++) dst = new File(q, base + "-" + i);
        if (!q.getCanonicalFile().equals(dst.getCanonicalFile().getParentFile())) throw new IOException(dst + " is not inside " + q);
        Files.move(dir.toPath(), dst.toPath(), StandardCopyOption.ATOMIC_MOVE);
        Entry e = new Entry(dir.getName(), version, keyId, nowMs, dst, reason);
        try {
            write(new File(dst, INFO), new JSONObject().put("id", e.id).put("version", version).put("keyId", keyId)
                    .put("reason", reason).put("at", Instant.ofEpochMilli(nowMs).toString()).toString(2));
        } catch (JSONException | IOException ignored) {
            // the move is what counts; list() falls back to the name and manifest
        }
        return e;
    }

    /** Every quarantined package in the roots, oldest first. */
    public static List<Entry> list(File... roots) {
        List<Entry> out = new ArrayList<>();
        for (File root : roots) {
            File[] dirs = root == null ? null : new File(root, DIR).listFiles(File::isDirectory);
            if (dirs == null) continue;
            for (File d : dirs) {
                JSONObject info = read(new File(d, INFO));
                String[] claim = claimed(d);
                String id = info != null ? info.optString("id", "") : "";
                if (id.isEmpty()) id = d.getName().contains("@") ? d.getName().substring(0, d.getName().indexOf('@')) : d.getName();
                long at = 0;
                try { at = info == null ? 0 : Instant.parse(info.optString("at")).toEpochMilli(); } catch (RuntimeException ignored) {}
                out.add(new Entry(id, info != null ? info.optString("version", claim[1]) : claim[1], info != null ? info.optString("keyId", claim[0]) : claim[0], at, d,
                        info != null ? info.optString("reason", KEY_REASON) : KEY_REASON));
            }
        }
        out.sort((a, b) -> Long.compare(a.atMs, b.atMs));
        return out;
    }

    /** The status-screen note for a quarantined package, in plain words. */
    public static String note(Entry e) {
        if (e.reason.startsWith("revoked by list")) // a signed revocation list (docs/REVOCATION.md)
            return "Model " + e.id + (e.version.isEmpty() ? "" : " " + e.version) + " was taken out of service: the publisher " + e.reason
                    + ". It is kept aside (not deleted) in " + e.dir + ".";
        return "Model " + e.id + (e.version.isEmpty() ? "" : " " + e.version) + " was taken out of service: it was signed by publisher key "
                + e.keyId + ", which this device no longer trusts. It is kept aside (not deleted) in " + e.dir
                + "; install it again from the hub to use it.";
    }

    private static JSONObject read(File f) {
        try { return f.isFile() ? new JSONObject(new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8)) : null; }
        catch (IOException | JSONException e) { return null; }
    }

    private static void write(File f, String text) throws IOException {
        File tmp = new File(f.getPath() + ".tmp");
        Files.write(tmp.toPath(), text.getBytes(StandardCharsets.UTF_8));
        Files.move(tmp.toPath(), f.toPath(), StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
    }
}
