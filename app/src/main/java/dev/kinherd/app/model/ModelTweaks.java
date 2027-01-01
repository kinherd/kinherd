// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/**
 * Per-device run settings for one installed model, set by an applied recipe ({@code models[]}: accelerators,
 * nnapiAccelerator, tweaks) and stored on the node; they override the package manifest without changing its signed
 * files. Every field is optional (null = the manifest's / runner's default). Immutable.
 */
public final class ModelTweaks {
    public static final ModelTweaks NONE = new ModelTweaks(null, null, null, null, null, null);

    /** Accelerator preference replacing the manifest's, or null. */
    public final List<ModelManifest.Accelerator> accelerators;
    /** NNAPI device for "npu" in the nnapi flavor, replacing the manifest's, or null. */
    public final String nnapiAccelerator;
    /** true: always hand the interpreter a mapped buffer; false: load the model into memory; null: runner default. */
    public final Boolean mmapModel;
    /** NNAPI fp16 relaxation (default true). */
    public final Boolean allowFp16;
    /** CPU threads for the classic interpreter, 1..64 as the recipe says. */
    public final Integer numThreads;
    /** Where these came from, e.g. "recipe tv-mt9638@3". */
    public final String source;

    public ModelTweaks(List<ModelManifest.Accelerator> accelerators, String nnapiAccelerator, Boolean mmapModel, Boolean allowFp16,
                       Integer numThreads, String source) {
        this.accelerators = accelerators == null || accelerators.isEmpty() ? null : Collections.unmodifiableList(new ArrayList<>(accelerators));
        this.nnapiAccelerator = nnapiAccelerator; this.mmapModel = mmapModel; this.allowFp16 = allowFp16;
        this.numThreads = numThreads; this.source = source;
    }

    /** These, with no more threads than the {@code cpus} there are. */
    ModelTweaks within(int cpus) {
        return numThreads == null || numThreads <= cpus ? this : new ModelTweaks(accelerators, nnapiAccelerator, mmapModel, allowFp16, cpus, source);
    }

    public boolean isEmpty() {
        return accelerators == null && nnapiAccelerator == null && mmapModel == null && allowFp16 == null && numThreads == null;
    }

    /** Parses accelerator names, dropping unknown ones and duplicates. */
    public static List<ModelManifest.Accelerator> accelerators(List<String> names) {
        List<ModelManifest.Accelerator> out = new ArrayList<>();
        if (names == null) return out;
        for (String n : names)
            for (ModelManifest.Accelerator a : ModelManifest.Accelerator.values())
                if (a.wire.equals(n) && !out.contains(a)) out.add(a);
        return out;
    }

    public JSONObject toJson() {
        try {
            JSONObject o = new JSONObject();
            if (accelerators != null) {
                JSONArray a = new JSONArray();
                for (ModelManifest.Accelerator x : accelerators) a.put(x.wire);
                o.put("accelerators", a);
            }
            if (nnapiAccelerator != null) o.put("nnapiAccelerator", nnapiAccelerator);
            if (mmapModel != null) o.put("mmapModel", mmapModel);
            if (allowFp16 != null) o.put("allowFp16", allowFp16);
            if (numThreads != null) o.put("numThreads", numThreads);
            if (source != null) o.put("source", source);
            return o;
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    public static ModelTweaks fromJson(JSONObject o) {
        if (o == null) return NONE;
        List<String> acc = new ArrayList<>();
        JSONArray a = o.optJSONArray("accelerators");
        if (a != null) for (int i = 0; i < a.length(); i++) acc.add(a.optString(i));
        return new ModelTweaks(accelerators(acc), o.has("nnapiAccelerator") ? o.optString("nnapiAccelerator") : null,
                o.has("mmapModel") ? o.optBoolean("mmapModel") : null, o.has("allowFp16") ? o.optBoolean("allowFp16") : null,
                o.has("numThreads") ? o.optInt("numThreads") : null, o.has("source") ? o.optString("source") : null);
    }

    @Override public String toString() { return toJson().toString(); }
}
