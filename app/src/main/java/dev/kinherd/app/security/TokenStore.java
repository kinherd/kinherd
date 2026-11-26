// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.security;

import org.json.JSONArray;
import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Set;
import java.util.regex.Pattern;

/**
 * Bearer tokens from gateway.conf's {@code "tokens"} object. Two forms per entry:
 * <pre>
 *   "&lt;token&gt;": "mac"                                                       (legacy: all models, default rate)
 *   "&lt;token&gt;": {"client":"ha", "models":["clip-l14-336"], "ratePerMinute":30}
 *   "&lt;token&gt;": {"client":"phone-hub", "hub":true, "ratePerMinute":6000}   (on a node: the hub's token)
 *   "&lt;token&gt;": {"client":"tv", "node":true}                              (on a hub: lets node "tv" register)
 * </pre>
 * Tokens shorter than 32 characters or with whitespace/control characters are rejected with a warning (the token
 * itself is never echoed). Only SHA-256 digests are kept, and lookup compares the digest of the presented token with
 * every stored digest without early exit, so timing reveals neither which token matched nor its length.
 */
public final class TokenStore {
    public static final int MIN_LENGTH = 32;
    private static final Pattern CLIENT = Pattern.compile("[A-Za-z0-9._-]{1,64}");

    private static final class Entry {
        final byte[] digest;
        final ClientToken token;
        Entry(byte[] digest, ClientToken token) { this.digest = digest; this.token = token; }
        /** A short public id: the first 16 hex characters of the token's SHA-256. */
        String id() {
            StringBuilder b = new StringBuilder();
            for (int i = 0; i < 8; i++) b.append(String.format("%02x", digest[i]));
            return b.toString();
        }
    }

    private final List<Entry> entries;
    private final List<String> warnings;

    private TokenStore(List<Entry> entries, List<String> warnings) {
        this.entries = entries;
        this.warnings = Collections.unmodifiableList(warnings);
    }

    /** Parses the tokens object. Invalid entries are skipped and described in {@link #warnings()}. */
    public static TokenStore parse(JSONObject tokens, int defaultRatePerMinute) {
        List<Entry> out = new ArrayList<>();
        List<String> warn = new ArrayList<>();
        int n = 0;
        for (Iterator<String> it = tokens.keys(); it.hasNext(); ) {
            String tok = it.next();
            n++;
            Object v = tokens.opt(tok);
            String client;
            Set<String> models = new LinkedHashSet<>();
            int rate = defaultRatePerMinute;
            boolean hub = false, node = false;
            long expires = 0;
            if (v instanceof String) {
                client = (String) v;
                models.add(ClientToken.ALL_MODELS);
            } else if (v instanceof JSONObject) {
                JSONObject o = (JSONObject) v;
                client = o.optString("client", "");
                JSONArray m = o.optJSONArray("models");
                if (m == null) models.add(ClientToken.ALL_MODELS);
                else for (int i = 0; i < m.length(); i++) if (!m.optString(i).isEmpty()) models.add(m.optString(i));
                if (o.has("ratePerMinute")) rate = o.optInt("ratePerMinute", -1);
                hub = o.optBoolean("hub", false);
                node = o.optBoolean("node", false);
                String exp = o.optString("expiresAt", "");
                if (!exp.isEmpty()) {
                    try { expires = java.time.Instant.parse(exp).toEpochMilli(); }
                    catch (java.time.format.DateTimeParseException e) { warn.add("token #" + n + ": expiresAt must be a UTC time like 2026-12-31T00:00:00Z, ignored"); continue; }
                }
            } else {
                warn.add("token #" + n + ": value must be a client name or an object");
                continue;
            }
            String label = "token #" + n + " (" + (CLIENT.matcher(client).matches() ? client : "?") + ")";
            if (!CLIENT.matcher(client).matches()) { warn.add(label + ": client name must match " + CLIENT.pattern()); continue; }
            if (tok.length() < MIN_LENGTH) { warn.add(label + ": token shorter than " + MIN_LENGTH + " chars, ignored"); continue; }
            if (!printable(tok)) { warn.add(label + ": token has whitespace or control characters, ignored"); continue; }
            if (models.isEmpty()) { warn.add(label + ": empty models list, ignored"); continue; }
            if (rate < 1 || rate > 100_000) { warn.add(label + ": ratePerMinute must be 1..100000, ignored"); continue; }
            if (hub && node) { warn.add(label + ": a token cannot be both \"hub\" and \"node\", ignored"); continue; }
            out.add(new Entry(digest(tok), new ClientToken(client, models, rate, hub, node, expires)));
        }
        return new TokenStore(out, warn);
    }

    /** Resolves an {@code Authorization} header value ({@code "Bearer <token>"}) to a client, or null. */
    public ClientToken authenticate(String authorization) {
        if (authorization == null || !authorization.regionMatches(true, 0, "Bearer ", 0, 7)) return null;
        byte[] given = digest(authorization.substring(7).trim());
        ClientToken hit = null;
        for (Entry e : entries) if (MessageDigest.isEqual(given, e.digest)) hit = e.token; // no early exit
        return hit;
    }

    public int size() { return entries.size(); }

    /**
     * One line per token for the status screen: client, short id, age and expiry. The age counts from when this
     * device first saw the token; first sightings are kept in {@code ages} (app-internal, ids only, never tokens).
     */
    public List<String> describe(java.io.File ages, long nowMs, long leaseUntilMs) {
        JSONObject seen;
        try { seen = ages != null && ages.isFile() ? new JSONObject(new String(java.nio.file.Files.readAllBytes(ages.toPath()), StandardCharsets.UTF_8)) : new JSONObject(); }
        catch (java.io.IOException | org.json.JSONException e) { seen = new JSONObject(); }
        List<String> out = new ArrayList<>();
        boolean changed = false;
        for (Entry e : entries) {
            String id = e.id();
            long first = seen.optLong(id, 0);
            if (first == 0) {
                first = nowMs;
                try { seen.put(id, first); changed = true; } catch (org.json.JSONException ignored) {}
            }
            long until = e.token.expiresAtMs;
            if (leaseUntilMs > 0 && (until == 0 || leaseUntilMs < until)) until = leaseUntilMs;
            String exp = leaseUntilMs == 0 ? "refused (no hub lease)" : until == 0 ? "no expiry" : until <= nowMs ? "EXPIRED" : "expires in " + human(until - nowMs);
            out.add("Local token " + e.token.client + " (" + id + "): " + human(nowMs - first) + " old, " + exp);
        }
        if (changed && ages != null) {
            try {
                java.io.File tmp = new java.io.File(ages.getPath() + ".tmp");
                java.nio.file.Files.write(tmp.toPath(), seen.toString().getBytes(StandardCharsets.UTF_8));
                java.nio.file.Files.move(tmp.toPath(), ages.toPath(), java.nio.file.StandardCopyOption.REPLACE_EXISTING);
            } catch (java.io.IOException ignored) {}
        }
        return out;
    }

    static String human(long ms) {
        long m = Math.max(0, ms) / 60_000;
        if (m < 60) return m + " min";
        if (m < 48 * 60) return (m / 60) + " h";
        return (m / 1440) + " d";
    }

    /** Number of tokens with the given role flag. */
    public int count(boolean hub, boolean node) {
        int n = 0;
        for (Entry e : entries) if (e.token.hub == hub && e.token.node == node) n++;
        return n;
    }

    /** A store without tokens (a node whose only caller is its hub, via {@link CallbackToken}). */
    public static TokenStore empty() { return new TokenStore(new ArrayList<>(), new ArrayList<>()); }

    static byte[] sha256(String s) { return digest(s); }

    public List<String> warnings() { return warnings; }

    private static boolean printable(String s) {
        for (int i = 0; i < s.length(); i++) { char c = s.charAt(i); if (c <= 0x20 || c >= 0x7f) return false; }
        return true;
    }

    private static byte[] digest(String s) {
        try { return MessageDigest.getInstance("SHA-256").digest(s.getBytes(StandardCharsets.UTF_8)); }
        catch (NoSuchAlgorithmException e) { throw new IllegalStateException(e); }
    }
}
