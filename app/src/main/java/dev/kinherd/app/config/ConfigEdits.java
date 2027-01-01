// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.config;

import dev.kinherd.app.trust.TrustedPublishers;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Iterator;
import java.util.List;
import java.util.regex.Pattern;

/**
 * Edits of gateway.conf the node makes itself: writing the hub link after pairing, and merging a recipe's
 * {@code node.config}. Both keep every other key, and the result is validated with {@link GatewayConfig#parse}
 * before it is returned, so the node never writes a config it cannot start with.
 */
public final class ConfigEdits {
    /** Keys a recipe may set. Never the hub link, tokens, trust, role, automatic apply or TLS material. */
    public static final List<String> RECIPE_KEYS = List.of("listen", "memoryBudgetMB", "queueSize", "keepAwake",
            "idleUnloadMinutes", "requestTimeoutSeconds", "maxImageSide");

    private ConfigEdits() {}

    /** A new config text and what changed. */
    public static final class Edit {
        public final String text;
        public final List<String> changed, ignored;
        Edit(String text, List<String> changed, List<String> ignored) { this.text = text; this.changed = changed; this.ignored = ignored; }
    }

    private static JSONObject parse(String conf) throws ConfigException {
        if (conf == null || conf.trim().isEmpty()) return new JSONObject();
        try { return new JSONObject(conf); } catch (JSONException e) { throw ConfigException.notJson(e); }
    }

    /**
     * The config after pairing: role node, a websocket hub link to {@code wsUrl} (with {@code certSha256} when the
     * pairing payload pinned the hub's certificate) and no token (the token lives in the vault and is supplied as
     * {@code vaultToken} when the config is read). {@code trust} are publisher keys verified out of band (or
     * confirmed by the user); they are added to {@code trustedPublishers}, never replacing configured ones.
     * {@code autoApplyRecipes} is set explicitly, from {@link #autoApplyAfterPairing}.
     */
    public static Edit paired(String conf, String wsUrl, String certSha256, String hubName, JSONArray trust, boolean autoApplyRecipes,
                              String vaultToken, String defaultName) throws ConfigException {
        JSONObject o = parse(conf);
        List<String> changed = new ArrayList<>();
        try {
            o.put("role", "node");
            JSONObject hub = new JSONObject().put("url", wsUrl).put("transport", "websocket");
            if (certSha256 != null) hub.put("certSha256", certSha256);
            o.put("hub", hub);
            changed.add("role");
            changed.add("hub");
            o.put("autoApplyRecipes", autoApplyRecipes);
            changed.add("autoApplyRecipes");
            if (addPublishers(o, trust)) changed.add("trustedPublishers");
            o.put("_pairedWith", hubName == null ? "hub" : hubName);
        } catch (JSONException e) { throw new IllegalStateException(e); }
        return validated(o, changed, new ArrayList<>(), vaultToken, defaultName);
    }

    /** Adds publisher keys the user confirmed by fingerprint. */
    public static Edit trustPublishers(String conf, JSONArray keys, String vaultToken, String defaultName) throws ConfigException {
        JSONObject o = parse(conf);
        List<String> changed = new ArrayList<>();
        if (addPublishers(o, keys)) changed.add("trustedPublishers");
        return validated(o, changed, new ArrayList<>(), vaultToken, defaultName);
    }

    /** Whether {@code conf}'s {@code trustedPublishers} lists every keyId in {@code keys}. */
    public static boolean trusts(String conf, JSONArray keys) {
        try {
            JSONArray cur = parse(conf).optJSONArray("trustedPublishers");
            List<String> have = cur == null ? new ArrayList<>() : TrustedPublishers.parse(cur).keyIds();
            for (int i = 0; i < keys.length(); i++) {
                JSONObject k = keys.optJSONObject(i);
                String id = k == null ? null : TrustedPublishers.parse(new JSONArray().put(k)).keyIds().get(0);
                if (id == null || !have.contains(id)) return false;
            }
            return true;
        } catch (ConfigException | IllegalArgumentException e) {
            return false;
        }
    }

    /** Sets one top-level key (e.g. "autoApplyRecipes" after the user enabled it in the app). */
    public static Edit set(String conf, String key, Object value, String vaultToken, String defaultName) throws ConfigException {
        JSONObject o = parse(conf);
        try { o.put(key, value); } catch (JSONException e) { throw new IllegalStateException(e); }
        return validated(o, new ArrayList<>(List.of(key)), new ArrayList<>(), vaultToken, defaultName);
    }

    /**
     * Whether automatic recipes are on after a pairing. The owner's choice wins and survives a reset and a re-pair:
     * a value already in {@code conf} is kept, whatever the new hub offers. Only a provisioning file that says so
     * ({@code fileAsks}, honoured when its publisher keys verified) sets it; a first pairing without a choice starts
     * with automatic recipes off, and the owner turns them on in the app.
     */
    public static boolean autoApplyAfterPairing(String conf, boolean keysVerified, boolean fromFile, Boolean fileAsks) throws ConfigException {
        if (fromFile && fileAsks != null) return keysVerified && fileAsks;
        JSONObject o = parse(conf);
        if (o.has("autoApplyRecipes")) return o.optBoolean("autoApplyRecipes", false);
        return false;
    }

    /**
     * The config after a local pairing reset: no hub link; not validated, it may not start. The owner's automatic
     * recipes choice is kept for the next pairing. {@code forgetPublishers}: also drop the trusted publisher keys
     * (and the trust-update state), so a key trusted for the old hub is never reused for the next one.
     */
    public static String resetPairing(String conf, boolean forgetPublishers) throws ConfigException {
        JSONObject o = parse(conf);
        o.remove("hub");
        o.remove("_pairedWith");
        if (forgetPublishers) {
            o.remove("trustedPublishers");
            o.remove("_trust");
        }
        try { return o.toString(2); } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    /** The token written into {@code conf}'s hub block by hand, or null: pairing leaves it out. */
    public static String hubToken(String conf) {
        try {
            JSONObject hub = parse(conf).optJSONObject("hub");
            String token = hub == null ? "" : hub.optString("token", "");
            return token.isEmpty() ? null : token;
        } catch (ConfigException e) { return null; }
    }

    /** Throws with the reason when a pairing could not be written into {@code conf}: asked before the code is spent. */
    public static void checkPairable(String conf, String defaultName) throws ConfigException {
        paired(conf, "wss://hub.example", null, "hub", null, false, "x".repeat(32), defaultName);
    }

    /** A {@code requireSignature} that is not false, also in a text that does not parse. */
    private static final Pattern SIGNED_ONLY = Pattern.compile("\\brequireSignature[\"']?\\s*[:=]\\W*+(?!false\\b)", Pattern.CASE_INSENSITIVE);

    /**
     * {@link #resetPairing} on the file. One that no pairing could be written into (not JSON, a setting that does not
     * parse) is moved to {@code <name>.bad} instead, so the next pairing starts clean, but never with a weaker
     * {@code requireSignature}; returns what happened then, for the person, else null. Only a reset does this.
     */
    public static String resetPairing(File f, boolean forgetPublishers, String defaultName) throws Exception {
        String[] moved = new String[1];
        ConfFile.edit(f, cur -> {
            try {
                String next = resetPairing(cur, forgetPublishers);
                checkPairable(next, defaultName);
                return next;
            } catch (ConfigException e) {
                File bad = new File(f.getPath() + ".bad");
                boolean signedOnly = SIGNED_ONLY.matcher(cur).find();
                ConfFile.writeAtomically(bad, cur, true);
                moved[0] = "The old " + f.getName() + " was broken (" + e.getMessage() + ") and is now " + bad.getName()
                        + ". Its settings are not used any more" + (signedOnly ? ", except \"requireSignature\": true" : "");
                if (signedOnly) return "{\"requireSignature\": true}";
                Files.delete(f.toPath());
                return null;
            }
        });
        return moved[0];
    }

    private static boolean addPublishers(JSONObject o, JSONArray add) throws ConfigException {
        if (add == null || add.length() == 0) return false;
        try { TrustedPublishers.parse(add); } catch (IllegalArgumentException e) { throw new ConfigException("publisher keys: " + e.getMessage()); }
        JSONArray cur = o.optJSONArray("trustedPublishers");
        if (cur == null) cur = new JSONArray();
        List<String> have = TrustedPublishers.parse(cur).keyIds();
        boolean changed = false;
        for (int i = 0; i < add.length(); i++) {
            JSONObject k = add.optJSONObject(i);
            String id = TrustedPublishers.parse(new JSONArray().put(k)).keyIds().get(0);
            if (have.contains(id)) continue;
            cur.put(k);
            have.add(id);
            changed = true;
        }
        try { o.put("trustedPublishers", cur); } catch (JSONException e) { throw new IllegalStateException(e); }
        return changed;
    }

    /** Merges a recipe's {@code node.config}: only {@link #RECIPE_KEYS}; anything else is reported as ignored. */
    public static Edit mergeRecipe(String conf, JSONObject recipeConfig, String vaultToken, String defaultName) throws ConfigException {
        JSONObject o = parse(conf);
        List<String> changed = new ArrayList<>(), ignored = new ArrayList<>();
        if (recipeConfig != null) for (Iterator<String> it = recipeConfig.keys(); it.hasNext(); ) {
            String k = it.next();
            if (!RECIPE_KEYS.contains(k)) { ignored.add(k); continue; }
            Object v = recipeConfig.opt(k);
            if (v != null && v.equals(o.opt(k))) continue;
            try { o.put(k, v); } catch (JSONException e) { throw new IllegalStateException(e); }
            changed.add(k);
        }
        return validated(o, changed, ignored, vaultToken, defaultName);
    }

    private static Edit validated(JSONObject o, List<String> changed, List<String> ignored, String vaultToken, String defaultName) throws ConfigException {
        String text;
        try { text = o.toString(2); } catch (JSONException e) { throw new IllegalStateException(e); }
        GatewayConfig.parse(text, defaultName, vaultToken, null); // throws with the reason
        return new Edit(text, changed, ignored);
    }
}
