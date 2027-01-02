// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import dev.kinherd.app.model.ModelTweaks;
import dev.kinherd.app.trust.CanonicalJson;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.regex.Pattern;

/**
 * A device recipe (schema 1, JSON as the hub sends it; see docs/RECIPES.md): which node flavor and config, which
 * model packages with which tweaks work on a device, the manual prerequisites, and the benchmark that proves it.
 * {@link #doc} is the parsed document the signature covers. Built with {@link #parse}; the node never trusts it
 * before {@code TrustedPublishers.verify(doc)}.
 */
public final class Recipe {
    public static final int SCHEMA = 1;
    private static final Pattern ID = Pattern.compile("[a-z0-9][a-z0-9._-]{0,127}");
    private static final Pattern MODEL_ID = Pattern.compile("[a-z0-9][a-z0-9._-]{0,63}");
    private static final Pattern MODEL_VERSION = Pattern.compile("[A-Za-z0-9][A-Za-z0-9._+-]{0,63}");
    private static final Pattern NNAPI_NAME = Pattern.compile("[A-Za-z0-9._-]{1,64}");

    public static final class RecipeException extends Exception {
        public RecipeException(String msg) { super(msg); }
    }

    public static final class Match {
        public final String manufacturer, model;
        public final List<String> soc, abi;
        /** OS family → constraint, e.g. "android" → ">=14", "sdk" → ">=34". */
        public final Map<String, String> os;
        public final int minRamMB;
        Match(String manufacturer, String model, List<String> soc, Map<String, String> os, List<String> abi, int minRamMB) {
            this.manufacturer = manufacturer; this.model = model; this.soc = soc; this.os = os; this.abi = abi; this.minRamMB = minRamMB;
        }
    }

    public static final class Prerequisite {
        public final String id, title;
        public final List<String> steps;
        Prerequisite(String id, String title, List<String> steps) { this.id = id; this.title = title; this.steps = steps; }
    }

    public static final class ModelSpec {
        public final String id, version;
        public final List<String> accelerators;
        public final String nnapiAccelerator;
        public final Boolean mmapModel, allowFp16;
        public final Integer numThreads;
        ModelSpec(String id, String version, List<String> accelerators, String nnapiAccelerator, Boolean mmapModel, Boolean allowFp16, Integer numThreads) {
            this.id = id; this.version = version; this.accelerators = accelerators; this.nnapiAccelerator = nnapiAccelerator;
            this.mmapModel = mmapModel; this.allowFp16 = allowFp16; this.numThreads = numThreads;
        }

        /** The run settings this spec gives the installed model. */
        public ModelTweaks tweaks(String source) {
            return new ModelTweaks(ModelTweaks.accelerators(accelerators), nnapiAccelerator, mmapModel, allowFp16, numThreads, source);
        }
    }

    public final Map<String, Object> doc;
    public final String id, title, author, adapter, flavor;
    public final int version;
    public final Match match;
    /** node.config: keys to merge into the node config (only some are honoured, see RecipeApplier). */
    public final JSONObject config;
    public final List<Prerequisite> prerequisites;
    public final List<ModelSpec> models;
    public final List<String> knownIssues;
    /** verify.benchmark.model, or null when the recipe has no benchmark. */
    public final String benchmarkModel;
    /** verify.benchmark.expect, e.g. p50InvokeMs → "<40". */
    public final Map<String, String> expect;
    /** signature.keyId, or null when unsigned (for display; verification is separate). */
    public final String signedBy;

    private Recipe(Map<String, Object> doc, JSONObject o) throws RecipeException {
        List<String> errs = new ArrayList<>();
        this.doc = doc;
        if (o.optInt("schema", -1) != SCHEMA) errs.add("schema: must be " + SCHEMA);
        id = o.optString("id", "");
        if (!ID.matcher(id).matches()) errs.add("id: must match " + ID.pattern());
        Object v = o.opt("version");
        version = v instanceof Number && ((Number) v).doubleValue() == ((Number) v).intValue() ? ((Number) v).intValue() : -1;
        if (version < 1) errs.add("version: must be a whole number ≥ 1");
        title = o.optString("title", id);
        author = o.optString("author", "");
        JSONObject m = o.optJSONObject("match");
        if (m == null) { errs.add("match: object required"); m = new JSONObject(); }
        Map<String, String> os = new LinkedHashMap<>();
        JSONObject oso = m.optJSONObject("os");
        if (oso != null) for (Iterator<String> it = oso.keys(); it.hasNext(); ) {
            String k = it.next();
            String c = oso.optString(k, "");
            try { VersionConstraint.parse(c); } catch (IllegalArgumentException e) { errs.add("match.os." + k + ": " + e.getMessage()); }
            os.put(k, c);
        }
        int minRam = m.optInt("minRamMB", 0);
        match = new Match(blank(m.optString("manufacturer", "")), blank(m.optString("model", "")), strings(m, "soc"), Collections.unmodifiableMap(os),
                strings(m, "abi"), Math.max(0, minRam));
        JSONObject node = o.optJSONObject("node");
        if (node == null) { errs.add("node: object required"); node = new JSONObject(); }
        adapter = node.optString("adapter", "");
        if (adapter.isEmpty()) errs.add("node.adapter: required");
        flavor = blank(node.optString("flavor", ""));
        JSONObject cfg = node.optJSONObject("config");
        config = cfg == null ? new JSONObject() : cfg;
        List<Prerequisite> pre = new ArrayList<>();
        JSONArray pa = o.optJSONArray("prerequisites");
        if (pa != null) for (int i = 0; i < pa.length(); i++) {
            JSONObject p = pa.optJSONObject(i);
            if (p == null) { errs.add("prerequisites[" + i + "]: must be an object"); continue; }
            pre.add(new Prerequisite(p.optString("id", ""), p.optString("title", p.optString("id", "")), strings(p, "steps")));
        }
        prerequisites = Collections.unmodifiableList(pre);
        List<ModelSpec> ms = new ArrayList<>();
        JSONArray ma = o.optJSONArray("models");
        if (ma != null) for (int i = 0; i < ma.length(); i++) {
            JSONObject x = ma.optJSONObject(i);
            String at = "models[" + i + "]";
            if (x == null) { errs.add(at + ": must be an object"); continue; }
            String mid = x.optString("id", "");
            if (!MODEL_ID.matcher(mid).matches()) errs.add(at + ".id: must match " + MODEL_ID.pattern());
            Object mv = x.opt("version");
            String ver = mv instanceof String ? (String) mv : mv instanceof Number ? CanonicalJson.write(mv) : "";
            if (!MODEL_VERSION.matcher(ver).matches()) errs.add(at + ".version: required (a string such as \"1\")");
            String nn = blank(x.optString("nnapiAccelerator", ""));
            if (nn != null && !NNAPI_NAME.matcher(nn).matches()) errs.add(at + ".nnapiAccelerator: must match " + NNAPI_NAME.pattern());
            JSONObject tw = x.optJSONObject("tweaks");
            if (tw == null) tw = new JSONObject();
            Boolean mmap = bool(tw, "mmapModel", at, errs), fp16 = bool(tw, "allowFp16", at, errs);
            Integer threads = null;
            if (tw.has("numThreads")) {
                int t = tw.optInt("numThreads", 0);
                if (t < 1 || t > 64 || !(tw.opt("numThreads") instanceof Number)) errs.add(at + ".tweaks.numThreads: must be 1..64");
                else threads = t;
            }
            List<String> acc = strings(x, "accelerators");
            for (String a : acc) if (!a.equals("gpu") && !a.equals("npu") && !a.equals("cpu")) errs.add(at + ".accelerators: " + a + " is not gpu, npu or cpu");
            ms.add(new ModelSpec(mid, ver, acc, nn, mmap, fp16, threads));
        }
        models = Collections.unmodifiableList(ms);
        knownIssues = strings(o, "knownIssues");
        JSONObject vb = o.optJSONObject("verify") == null ? null : o.optJSONObject("verify").optJSONObject("benchmark");
        Map<String, String> ex = new LinkedHashMap<>();
        if (vb != null) {
            benchmarkModel = blank(vb.optString("model", ""));
            if (benchmarkModel == null) errs.add("verify.benchmark.model: required");
            JSONObject e = vb.optJSONObject("expect");
            if (e != null) for (Iterator<String> it = e.keys(); it.hasNext(); ) {
                String k = it.next();
                String val = e.optString(k, "");
                try { Expectation.parse(val); } catch (IllegalArgumentException x) { errs.add("verify.benchmark.expect." + k + ": " + x.getMessage()); }
                ex.put(k, val);
            }
        } else benchmarkModel = null;
        expect = Collections.unmodifiableMap(ex);
        JSONObject sig = o.optJSONObject("signature");
        signedBy = sig == null ? null : blank(sig.optString("keyId", "").toLowerCase(java.util.Locale.ROOT)); // as TrustedPublishers.verify reads it
        if (!errs.isEmpty()) throw new RecipeException((id.isEmpty() ? "recipe" : id) + ": " + String.join("; ", errs));
    }

    /** Validates a parsed recipe document. */
    public static Recipe parse(Map<String, Object> doc) throws RecipeException {
        try { return new Recipe(doc, new JSONObject(CanonicalJson.write(doc))); }
        catch (JSONException e) { throw new RecipeException("recipe: " + e.getMessage()); }
    }

    public static Recipe parse(String json) throws RecipeException {
        try { return parse(CanonicalJson.parseObject(json)); }
        catch (CanonicalJson.JsonException e) { throw new RecipeException("recipe is not valid JSON: " + e.getMessage()); }
    }

    /** "id@version", as used in notes and tweak sources. */
    public String ref() { return id + "@" + version; }

    private static String blank(String s) { return s == null || s.trim().isEmpty() ? null : s.trim(); }

    private static Boolean bool(JSONObject o, String k, String at, List<String> errs) {
        if (!o.has(k)) return null;
        Object v = o.opt(k);
        if (!(v instanceof Boolean)) { errs.add(at + ".tweaks." + k + ": must be true or false"); return null; }
        return (Boolean) v;
    }

    /** A string or an array of strings → list. */
    private static List<String> strings(JSONObject o, String k) {
        List<String> out = new ArrayList<>();
        Object v = o.opt(k);
        if (v instanceof String) { if (!((String) v).trim().isEmpty()) out.add(((String) v).trim()); }
        else if (v instanceof JSONArray) {
            JSONArray a = (JSONArray) v;
            for (int i = 0; i < a.length(); i++) if (!a.optString(i, "").trim().isEmpty()) out.add(a.optString(i).trim());
        }
        return Collections.unmodifiableList(out);
    }
}
