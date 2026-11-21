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
            out.add(new Entry(digest(tok), new ClientToken(client, models, rate, hub, node)));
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
