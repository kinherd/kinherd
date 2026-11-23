// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import dev.kinherd.app.model.ModelTweaks;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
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

    public static final class Outcome {
        public final int version;
        public final String status, notes;
        public final long atMs;
        Outcome(int version, String status, String notes, long atMs) { this.version = version; this.status = status; this.notes = notes; this.atMs = atMs; }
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
                if (x != null) outcomes.put(k, new Outcome(x.optInt("version"), x.optString("status"), x.optString("notes"), x.optLong("atMs")));
            }
            if (tw != null) for (Iterator<String> it = tw.keys(); it.hasNext(); ) {
                String k = it.next();
                tweaks.put(k, ModelTweaks.fromJson(tw.optJSONObject(k)));
            }
        } catch (IOException | JSONException ignored) {
            // a corrupt file only means recipes are applied again
        }
    }

    public synchronized Outcome outcome(String recipeId) { return outcomes.get(recipeId); }

    public synchronized void record(String recipeId, int version, String status, String notes, long atMs) {
        outcomes.put(recipeId, new Outcome(version, status, notes, atMs));
        save();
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

    public synchronized void putTweaks(String modelId, ModelTweaks t) {
        if (t == null || t.isEmpty()) tweaks.remove(modelId); else tweaks.put(modelId, t);
        save();
    }

    private void save() {
        if (file == null) return;
        try {
            JSONObject oc = new JSONObject(), tw = new JSONObject();
            for (Map.Entry<String, Outcome> e : outcomes.entrySet())
                oc.put(e.getKey(), new JSONObject().put("version", e.getValue().version).put("status", e.getValue().status)
                        .put("notes", e.getValue().notes).put("atMs", e.getValue().atMs));
            for (Map.Entry<String, ModelTweaks> e : tweaks.entrySet()) tw.put(e.getKey(), e.getValue().toJson());
            File dir = file.getAbsoluteFile().getParentFile();
            if (dir != null && !dir.isDirectory()) //noinspection ResultOfMethodCallIgnored
                dir.mkdirs();
            File tmp = new File(file.getPath() + ".tmp");
            Files.write(tmp.toPath(), new JSONObject().put("outcomes", oc).put("tweaks", tw).toString(2).getBytes(StandardCharsets.UTF_8));
            Files.move(tmp.toPath(), file.toPath(), StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
        } catch (IOException | JSONException ignored) {
            // best effort: state is also kept in memory for this process
        }
    }
}
