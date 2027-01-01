// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import dev.kinherd.app.config.ConfFile;
import dev.kinherd.app.model.ModelTweaks;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.Map;

/**
 * What the node remembers about recipes across restarts (app-internal {@code recipes.json}): the last outcome per
 * recipe id (so a recipe is applied automatically once per version, not after every reconnect) and the model tweaks
 * of applied recipes (read by the core when it builds the model registry). Thread-safe; written atomically.
 */
public final class RecipeStore {
    private final File file;
    private final Map<String, Outcome> outcomes = new LinkedHashMap<>();
    private final Map<String, ModelTweaks> tweaks = new LinkedHashMap<>();
    private final Map<String, String> tweakSigners = new LinkedHashMap<>(); // model id → the recipe's publisher key
    private final Map<String, String> tweakRecipes = new LinkedHashMap<>(); // model id → the recipe id that set them
    /** Provision requests the owner opted in to on this device (docs/PROVISION.md): request id → "recipeId@version". */
    private final Map<String, String> consents = new LinkedHashMap<>();

    /** Outcome status of a recipe whose publisher key is no longer trusted. */
    public static final String REVOKED = "revoked";

    public static final class Outcome {
        public final int version;
        public final String status, notes;
        public final long atMs;
        /** The recipe's publisher key (keyId), "" when unknown (recorded before it was kept). */
        public final String signer;
        /** How often this version was started, counting the one under way. */
        public final int tries;
        /** When a failure that may pass (the hub not reached, a cut download) is tried again; 0 = not by itself. */
        public final long retryAtMs;
        /** A tap on Apply started it: its further tries do not need automatic recipes. */
        public final boolean tapped;
        Outcome(int version, String status, String notes, long atMs, String signer) { this(version, status, notes, atMs, signer, 0, 0, false); }
        Outcome(int version, String status, String notes, long atMs, String signer, int tries, long retryAtMs, boolean tapped) {
            this.version = version; this.status = status; this.notes = notes; this.atMs = atMs; this.signer = signer == null ? "" : signer;
            this.tries = tries; this.retryAtMs = retryAtMs; this.tapped = tapped;
        }
    }

    public RecipeStore(File file) {
        this.file = file;
        load();
    }

    private void load() {
        if (file == null || !file.isFile()) return;
        try {
            JSONObject o = new JSONObject(new String(Files.readAllBytes(file.toPath()), StandardCharsets.UTF_8));
            JSONObject oc = o.optJSONObject("outcomes"), tw = o.optJSONObject("tweaks");
            if (oc != null) for (Iterator<String> it = oc.keys(); it.hasNext(); ) {
                String k = it.next();
                JSONObject x = oc.optJSONObject(k);
                if (x != null) outcomes.put(k, new Outcome(x.optInt("version"), x.optString("status"), x.optString("notes"), x.optLong("atMs"), x.optString("signer", ""),
                        x.optInt("tries"), x.optLong("retryAtMs"), x.optBoolean("tapped")));
            }
            if (tw != null) for (Iterator<String> it = tw.keys(); it.hasNext(); ) {
                String k = it.next();
                tweaks.put(k, ModelTweaks.fromJson(tw.optJSONObject(k)));
            }
            JSONObject ts = o.optJSONObject("tweakSigners");
            if (ts != null) for (Iterator<String> it = ts.keys(); it.hasNext(); ) { String k = it.next(); tweakSigners.put(k, ts.optString(k, "")); }
            JSONObject tr = o.optJSONObject("tweakRecipes");
            if (tr != null) for (Iterator<String> it = tr.keys(); it.hasNext(); ) { String k = it.next(); tweakRecipes.put(k, tr.optString(k, "")); }
            JSONObject pc = o.optJSONObject("provisionConsents");
            if (pc != null) for (Iterator<String> it = pc.keys(); it.hasNext(); ) { String k = it.next(); consents.put(k, pc.optString(k, "")); }
        } catch (IOException | JSONException ignored) {
            // a corrupt file only means recipes are applied again
        }
    }

    public synchronized Outcome outcome(String recipeId) { return outcomes.get(recipeId); }

    /** The newest outcome of this recipe version, its own or that of an add-on, with its key; null without one. */
    synchronized Map.Entry<String, Outcome> newest(String recipeId, int version) {
        Map.Entry<String, Outcome> last = null;
        for (Map.Entry<String, Outcome> e : outcomes.entrySet()) {
            Outcome o = e.getValue();
            if (o.version != version || !recipeOf(e.getKey()).equals(recipeId)) continue;
            if (last == null || o.atMs >= last.getValue().atMs) last = Map.entry(e.getKey(), o);
        }
        return last;
    }

    public synchronized void record(String recipeId, int version, String status, String notes, long atMs) {
        record(recipeId, version, status, notes, atMs, "");
    }

    /** Records an outcome with the recipe's publisher key ({@code signer}, a keyId). */
    public synchronized void record(String recipeId, int version, String status, String notes, long atMs, String signer) {
        record(recipeId, version, status, notes, atMs, signer, 0, 0, false);
    }

    /**
     * As above, with the tries so far, when the next one is due (0 = none) and whether a tap started them; false when it
     * could not be saved.
     */
    public synchronized boolean record(String recipeId, int version, String status, String notes, long atMs, String signer, int tries, long retryAtMs,
                                       boolean tapped) {
        outcomes.put(recipeId, new Outcome(version, status, notes, atMs, signer, tries, retryAtMs, tapped));
        return save();
    }

    /**
     * Applies the trusted publisher keys: an outcome whose signer is not trusted becomes {@link #REVOKED} and the
     * tweaks a recipe by such a signer set are dropped; a revoked outcome whose signer is trusted again is forgotten
     * (so the recipe is applied again). Outcomes and tweaks recorded before the signer was kept (no signer) are
     * dropped too, so those recipes apply again when the hub sends them. Returns the forgotten recipe ids.
     */
    public synchronized java.util.List<String> dropUntrusted(java.util.Collection<String> trustedKeyIds, long nowMs) {
        java.util.Set<String> trusted = new java.util.HashSet<>();
        for (String k : trustedKeyIds) trusted.add(k.toLowerCase(java.util.Locale.ROOT));
        java.util.List<String> retrusted = new java.util.ArrayList<>();
        boolean changed = false;
        for (Map.Entry<String, Outcome> e : new java.util.ArrayList<>(outcomes.entrySet())) {
            Outcome o = e.getValue();
            if (o.signer.isEmpty()) { // unknown signer: forget it, the recipe applies (and is verified) again
                outcomes.remove(e.getKey());
                retrusted.add(e.getKey());
                changed = true;
                continue;
            }
            boolean ok = trusted.contains(o.signer.toLowerCase(java.util.Locale.ROOT));
            if (!ok && !REVOKED.equals(o.status)) {
                outcomes.put(e.getKey(), new Outcome(o.version, REVOKED, "signed by publisher key " + o.signer + ", which this device no longer trusts", nowMs, o.signer));
                changed = true;
            } else if (ok && REVOKED.equals(o.status)) {
                outcomes.remove(e.getKey());
                retrusted.add(e.getKey());
                changed = true;
            }
        }
        for (String model : new java.util.ArrayList<>(tweaks.keySet())) {
            String signer = tweakSigners.getOrDefault(model, "");
            if (signer.isEmpty() || !trusted.contains(signer.toLowerCase(java.util.Locale.ROOT))) {
                tweaks.remove(model);
                tweakSigners.remove(model);
                changed = true;
            }
        }
        if (changed) save();
        return retrusted;
    }

    /** Drops the outcomes {@code drop} selects (so those recipes count as not applied again); returns their ids. */
    public synchronized java.util.List<String> forget(java.util.function.Predicate<Outcome> drop) {
        java.util.List<String> out = new java.util.ArrayList<>();
        for (Map.Entry<String, Outcome> e : outcomes.entrySet()) if (drop.test(e.getValue())) out.add(e.getKey());
        for (String id : out) outcomes.remove(id);
        if (!out.isEmpty()) save();
        return out;
    }

    public synchronized Map<String, ModelTweaks> tweaks() { return Collections.unmodifiableMap(new LinkedHashMap<>(tweaks)); }

    public synchronized void putTweaks(String modelId, ModelTweaks t) { putTweaks(modelId, t, ""); }

    /** Sets a model's tweaks from a recipe signed by {@code signer} (a keyId). */
    public synchronized void putTweaks(String modelId, ModelTweaks t, String signer) { putTweaks(modelId, t, signer, ""); }

    /** Sets a model's tweaks from recipe {@code recipeId} signed by {@code signer}. */
    public synchronized void putTweaks(String modelId, ModelTweaks t, String signer, String recipeId) {
        if (t == null || t.isEmpty()) { tweaks.remove(modelId); tweakSigners.remove(modelId); tweakRecipes.remove(modelId); }
        else { tweaks.put(modelId, t); tweakSigners.put(modelId, signer == null ? "" : signer); tweakRecipes.put(modelId, recipeId == null ? "" : recipeId); }
        save();
    }

    /** Drops the tweaks recipe {@code recipeId} set. */
    public synchronized void dropTweaksOf(String recipeId) {
        boolean changed = false;
        for (String model : new java.util.ArrayList<>(tweaks.keySet())) if (recipeId.equals(tweakRecipes.get(model))) {
            tweaks.remove(model); tweakSigners.remove(model); tweakRecipes.remove(model);
            changed = true;
        }
        if (changed) save();
    }

    /** The owner opted in on this device to provision request {@code request} for recipe {@code ref} ("id@version"). */
    public synchronized void consent(String request, String ref) { consents.put(request, ref); save(); }

    /** The owner withdrew from {@code request}: its add-on is no longer applied (and its outcome forgotten). */
    public synchronized void withdraw(String request) {
        consents.remove(request);
        outcomes.keySet().removeIf(k -> k.startsWith("provision:" + request + ":"));
        save();
    }

    /** Forgets one outcome (an add-on whose request was withdrawn before it ran). */
    public synchronized void dropOutcome(String key) { if (outcomes.remove(key) != null) save(); }

    /** The recipe ("id@version") the owner opted in to for {@code request}, or null. */
    public synchronized String consented(String request) { return consents.get(request); }

    /** The recipe id an outcome key belongs to: itself, or the recipe of a "provision:<request>:<recipeId>" add-on key. */
    static String recipeOf(String key) { return key.startsWith("provision:") ? key.substring(key.lastIndexOf(':') + 1) : key; }

    /** Notes prefix of an outcome a signed revocation list caused. */
    public static final String REVOKED_BY_LIST = "revoked by list serial ";

    /**
     * Applies a signed revocation list (docs/REVOCATION.md): the outcome of a recipe it names becomes {@link #REVOKED}
     * and the tweaks that recipe set are dropped (tweaks whose recipe is unknown are dropped too while any recipe is
     * revoked); an outcome revoked by an earlier list that this one no longer names is forgotten, so the recipe applies
     * again. Returns the forgotten recipe ids.
     */
    public synchronized java.util.List<String> dropRevoked(dev.kinherd.app.trust.RevocationList list, long nowMs) {
        java.util.List<String> forgotten = new java.util.ArrayList<>();
        if (list == null) return forgotten;
        boolean changed = false;
        java.util.Set<String> revoked = new java.util.HashSet<>();
        for (Map.Entry<String, Outcome> e : new java.util.ArrayList<>(outcomes.entrySet())) {
            Outcome o = e.getValue();
            boolean named = list.recipeRevoked(recipeOf(e.getKey()), o.version); // add-on keys name their recipe too
            if (named) revoked.add(e.getKey());
            if (named && !(REVOKED.equals(o.status) && o.notes.startsWith(REVOKED_BY_LIST + list.serial))) {
                outcomes.put(e.getKey(), new Outcome(o.version, REVOKED, REVOKED_BY_LIST + list.serial, nowMs, o.signer));
                changed = true;
            } else if (!named && REVOKED.equals(o.status) && o.notes.startsWith(REVOKED_BY_LIST)) {
                outcomes.remove(e.getKey());
                forgotten.add(e.getKey());
                changed = true;
            }
        }
        for (String model : new java.util.ArrayList<>(tweaks.keySet())) {
            String rid = tweakRecipes.getOrDefault(model, "");
            if (revoked.contains(rid) || (rid.isEmpty() && !revoked.isEmpty())) {
                tweaks.remove(model); tweakSigners.remove(model); tweakRecipes.remove(model);
                changed = true;
            }
        }
        if (changed) save();
        return forgotten;
    }

    /** False when the file could not be written. */
    private boolean save() {
        if (file == null) return true;
        try {
            JSONObject oc = new JSONObject(), tw = new JSONObject();
            for (Map.Entry<String, Outcome> e : outcomes.entrySet())
                oc.put(e.getKey(), new JSONObject().put("version", e.getValue().version).put("status", e.getValue().status)
                        .put("notes", e.getValue().notes).put("atMs", e.getValue().atMs).put("signer", e.getValue().signer)
                        .put("tries", e.getValue().tries).put("retryAtMs", e.getValue().retryAtMs)
                        .put("tapped", e.getValue().tapped));
            for (Map.Entry<String, ModelTweaks> e : tweaks.entrySet()) tw.put(e.getKey(), e.getValue().toJson());
            JSONObject ts = new JSONObject();
            for (Map.Entry<String, String> e : tweakSigners.entrySet()) ts.put(e.getKey(), e.getValue());
            JSONObject tr = new JSONObject();
            for (Map.Entry<String, String> e : tweakRecipes.entrySet()) tr.put(e.getKey(), e.getValue());
            JSONObject pc = new JSONObject();
            for (Map.Entry<String, String> e : consents.entrySet()) pc.put(e.getKey(), e.getValue());
            File dir = file.getAbsoluteFile().getParentFile();
            if (dir != null && !dir.isDirectory()) //noinspection ResultOfMethodCallIgnored
                dir.mkdirs();
            ConfFile.writeAtomically(file, new JSONObject().put("outcomes", oc).put("tweaks", tw).put("tweakSigners", ts).put("tweakRecipes", tr).put("provisionConsents", pc).toString(2), true);
            return true;
        } catch (IOException | JSONException e) {
            return false; // state is also kept in memory for this process
        }
    }
}
