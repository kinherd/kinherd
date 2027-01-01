// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import dev.kinherd.app.node.NodeProtocol;
import dev.kinherd.app.runtime.Timings;
import dev.kinherd.app.trust.TrustedPublishers;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.function.Function;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Applies one recipe, step by step, stopping at the first failure:
 * <ol>
 *   <li>signature: must verify against {@code trustedPublishers} → else <b>failed</b>, and the signed revocation list must
 *       not name the recipe → else <b>revoked</b>; both are checked again after the packages arrived;</li>
 *   <li>match: re-checked against this device → else <b>skipped</b>; adapter must be {@code android} and
 *       {@code node.flavor} (if set) this build's flavor → else <b>skipped</b> ("needs flavor nnapi");</li>
 *   <li>packages: each {@code models[]} entry is downloaded, verified and installed ({@link Env#install});</li>
 *   <li>tweaks: each model's accelerators / nnapiAccelerator / tweaks are stored for the registry;</li>
 *   <li>config: {@code node.config} is merged into gateway.conf (allowed keys only; hub and token never);</li>
 *   <li>reload: the core restarts so packages, tweaks and config take effect;</li>
 *   <li>verify: {@code verify.benchmark.model} runs {@value #RUNS} times on a probe image (after one warm-up);
 *       the result goes to the hub as a {@code benchmark} message and is compared with {@code expect}.</li>
 * </ol>
 * Whatever happens, the hub gets {@code {"type":"recipeStatus","recipe","version","status","notes"}}. Steps that
 * already ran are not rolled back on a later failure (the notes say how far it got).
 */
public final class RecipeApplier {
    public static final int RUNS = 10;
    public static final String APPLIED = "applied", FAILED = "failed", SKIPPED = "skipped";
    /** Notes of a recipe refused because its signature did not verify against the trusted publisher keys. */
    public static final String SIGNATURE_NOTE = "signature: ";
    /** {@link Env#startBlocked}: a download would cost mobile data. */
    public static final String METERED = "the network is metered";
    private static final Pattern EXPECT_KEY = Pattern.compile("p(\\d{1,2})(Invoke|Total|Runner)?Ms", Pattern.CASE_INSENSITIVE);

    /** The node's side of each step; the Android implementation lives in the app, tests use fakes. */
    public interface Env {
        String flavor();
        DeviceFacts device();
        TrustedPublishers publishers();
        /**
         * Downloads, verifies and installs one package; returns a short note ("installed x v1" / "already installed").
         * An IOException is worth another try (the hub was not reached, a download was cut), anything else is not.
         */
        String install(String id, String version) throws Exception;
        void saveTweaks(Recipe r, Recipe.ModelSpec m) throws Exception;
        /** Merges node.config; returns the keys changed (and notes ignored ones in the text it returns). */
        String mergeConfig(Recipe r) throws Exception;
        /** Restarts the core and blocks until the new one is up; an IOException when serving was turned off meanwhile. */
        void reload() throws Exception;
        Bench benchmark(String model, int warmup, int runs) throws Exception;
        /**
         * Why an automatic benchmark may not run now (the owner protections pause the node: on battery, in use, ...),
         * or null. A recipe applied while paused is applied without its benchmark, so no model is loaded for it.
         */
        default String benchmarkBlocked() { return null; }
        /**
         * Why a recipe should not start by itself now, or null: no hub link that is {@link dev.kinherd.app.node.HubLink#ready},
         * or, with {@code downloads}, a metered network ({@link #METERED}).
         */
        default String startBlocked(boolean downloads) { return null; }
        /** Sends a frame to the hub now or as soon as the link is back. */
        void send(String frame);
        /** Progress for the status screen. */
        void progress(Recipe r, String step);
    }

    /**
     * Timings of a benchmark: per run, the runner's invoke time, the runner total and the wall time, plus (when the
     * env records them) each stage of {@link #STAGES}, so the status notes say where the wall time went.
     */
    public static final class Bench {
        /** Stages reported in the notes, in pipeline order ({@code readout} holds an asynchronous accelerator's wait). */
        public static final List<String> STAGES = List.of(Timings.QUEUE, Timings.RENDER, Timings.PACK, Timings.INVOKE, Timings.READOUT,
                Timings.POSTPROCESS);
        public final String version, backend;
        public final List<String> skipped;
        public final double[] invokeMs, runnerMs, totalMs;
        /** Per-stage times (ms per run) keyed by {@link #STAGES} names; empty when not recorded. */
        public final Map<String, double[]> stageMs;
        public Bench(String version, String backend, List<String> skipped, double[] invokeMs, double[] runnerMs, double[] totalMs) {
            this(version, backend, skipped, invokeMs, runnerMs, totalMs, Map.of());
        }
        public Bench(String version, String backend, List<String> skipped, double[] invokeMs, double[] runnerMs, double[] totalMs,
                     Map<String, double[]> stageMs) {
            this.version = version; this.backend = backend; this.skipped = skipped == null ? List.of() : List.copyOf(skipped);
            this.invokeMs = invokeMs.clone(); this.runnerMs = runnerMs.clone(); this.totalMs = totalMs.clone();
            Map<String, double[]> m = new LinkedHashMap<>();
            for (String k : STAGES) if (stageMs.containsKey(k)) m.put(k, stageMs.get(k).clone());
            this.stageMs = Collections.unmodifiableMap(m);
        }
    }

    /** The final status and notes, as sent to the hub. */
    public static final class Outcome {
        public final String status, notes;
        /** What made a failure that another try may get past; null when it would end the same way. */
        public final IOException passing;
        Outcome(String status, String notes) { this(status, notes, null); }
        Outcome(String status, String notes, IOException passing) { this.status = status; this.notes = notes; this.passing = passing; }
        @Override public String toString() { return status + (notes.isEmpty() ? "" : ": " + notes); }
    }

    private final Env env;
    private final Function<Recipe, String> revoked;

    public RecipeApplier(Env env) { this(env, r -> null); }

    /** @param revoked why the signed revocation list forbids a recipe, or null */
    public RecipeApplier(Env env, Function<Recipe, String> revoked) { this.env = env; this.revoked = revoked; }

    public Outcome apply(Recipe r) { return apply(r, null); }

    /**
     * Applies {@code r}; with {@code provisionRequest} as an <b>add-on</b> for that provision request (docs/PROVISION.md):
     * its packages are installed and its benchmark runs as usual, but its {@code node.config} is not merged, so it
     * never changes the device's own recipe settings. The status names the request.
     */
    public Outcome apply(Recipe r, String provisionRequest) {
        Outcome o;
        try { o = run(r, provisionRequest != null); }
        catch (OutOfMemoryError e) { o = new Outcome(FAILED, "not enough memory", new IOException("not enough memory")); } // may fit next time
        env.send(NodeProtocol.recipeStatus(r.id, r.version, o.status, o.notes, provisionRequest));
        return o;
    }

    private Outcome run(Recipe r, boolean addOn) {
        List<String> done = new ArrayList<>();
        env.progress(r, "checking signature");
        Outcome no = refused(r);
        if (no != null) return no;
        String why = RecipeMatcher.mismatch(r, env.device());
        if (why != null) return new Outcome(SKIPPED, "does not match this device: " + why);
        if (!"android".equals(r.adapter)) return new Outcome(SKIPPED, "needs adapter " + r.adapter + " (this node is android)");
        if (r.flavor != null && !r.flavor.equals(env.flavor()))
            return new Outcome(SKIPPED, "needs flavor " + r.flavor + " (this build is " + env.flavor() + ")");
        for (Recipe.ModelSpec m : r.models) {
            env.progress(r, "installing " + m.id + " v" + m.version);
            try { done.add(env.install(m.id, m.version)); }
            catch (Exception e) { return fail("package " + m.id + " v" + m.version + ": " + msg(e), done, e); }
        }
        no = refused(r); // again: a download takes long enough for a key or the recipe to be revoked meanwhile
        if (no != null) return no;
        if (addOn) { // its tweaks could overwrite those the device's own recipe set for a shared model
            if (!r.models.isEmpty()) done.add("tweaks not applied (add-on recipe)");
        } else try {
            for (Recipe.ModelSpec m : r.models) env.saveTweaks(r, m);
            if (!r.models.isEmpty()) done.add("tweaks saved");
        } catch (Exception e) { return fail("tweaks: " + msg(e), done); }
        if (r.config.length() > 0 && addOn) {
            done.add("node config not applied (add-on recipe)");
        } else if (r.config.length() > 0) {
            env.progress(r, "updating node config");
            try { done.add(env.mergeConfig(r)); }
            catch (Exception e) { return fail("config: " + msg(e), done); }
        }
        env.progress(r, "reloading models");
        try { env.reload(); }
        catch (Exception e) { return fail("reload: " + msg(e), done, e); }
        if (r.benchmarkModel == null) return new Outcome(APPLIED, String.join("; ", done) + (done.isEmpty() ? "" : "; ") + "no benchmark in recipe");
        String blocked = env.benchmarkBlocked();
        if (blocked != null) {
            done.add("benchmark " + r.benchmarkModel + " postponed (paused: " + blocked + ")");
            return new Outcome(APPLIED, String.join("; ", done));
        }
        env.progress(r, "benchmarking " + r.benchmarkModel);
        Bench b;
        try { b = env.benchmark(r.benchmarkModel, 1, RUNS); }
        catch (Exception e) {
            env.send(NodeProtocol.benchmark(new JSONArray().put(failedResult(r, msg(e)))));
            return fail("benchmark " + r.benchmarkModel + ": " + msg(e), done);
        }
        List<String> misses = new ArrayList<>(), seen = new ArrayList<>();
        for (Map.Entry<String, String> e : r.expect.entrySet()) {
            Matcher km = EXPECT_KEY.matcher(e.getKey());
            if (!km.matches()) { seen.add("ignored expect." + e.getKey()); continue; }
            int p = Integer.parseInt(km.group(1));
            String kind = km.group(2) == null ? "runner" : km.group(2).toLowerCase(Locale.ROOT);
            double v = percentile("invoke".equals(kind) ? b.invokeMs : "total".equals(kind) ? b.totalMs : b.runnerMs, p);
            Expectation x = Expectation.parse(e.getValue());
            String line = e.getKey() + " " + fmt(v) + " (want " + x + ")";
            if (!x.holds(v)) misses.add(line); else seen.add(line);
        }
        env.send(NodeProtocol.benchmark(new JSONArray().put(result(r, b))));
        String bench = "benchmark " + r.benchmarkModel + " on " + b.backend + ": p50 invoke " + fmt(percentile(b.invokeMs, 50)) + " ms, total "
                + fmt(percentile(b.totalMs, 50)) + " ms (" + b.totalMs.length + " runs" + stages(b) + ")";
        done.add(bench);
        if (!misses.isEmpty()) return fail("expectation not met: " + String.join(", ", misses), done);
        if (!seen.isEmpty()) done.add(String.join(", ", seen));
        return new Outcome(APPLIED, String.join("; ", done));
    }

    /** Why the signature or the revocation list forbids {@code r} now, or null. */
    private Outcome refused(Recipe r) {
        try { env.publishers().verify(r.doc); }
        catch (TrustedPublishers.SignatureException e) { return new Outcome(FAILED, SIGNATURE_NOTE + e.getMessage()); }
        String why = revoked.apply(r);
        return why == null ? null : new Outcome(RecipeStore.REVOKED, why);
    }

    /** {@code ", p50 queue 0.1, render 2.0, … ms"}, or "" when the env did not record stages. */
    private static String stages(Bench b) {
        if (b.stageMs.isEmpty()) return "";
        StringBuilder s = new StringBuilder();
        for (Map.Entry<String, double[]> e : b.stageMs.entrySet())
            s.append(s.length() == 0 ? "" : ", ").append(e.getKey()).append(' ').append(fmt(percentile(e.getValue(), 50)));
        return "; p50 " + s + " ms";
    }

    private static Outcome fail(String why, List<String> done) {
        return new Outcome(FAILED, why + (done.isEmpty() ? "" : " (done before: " + String.join("; ", done) + ")"));
    }

    private static Outcome fail(String why, List<String> done, Exception e) {
        Outcome o = fail(why, done);
        return e instanceof IOException ? new Outcome(o.status, o.notes, (IOException) e) : o;
    }

    private static String msg(Exception e) { return e.getMessage() == null ? e.getClass().getSimpleName() : e.getMessage(); }

    /** Nearest-rank percentile, 0.1 ms resolution; NaN without samples. */
    static double percentile(double[] s, double p) {
        if (s.length == 0) return Double.NaN;
        double[] x = s.clone();
        Arrays.sort(x);
        int rank = (int) Math.ceil(p / 100.0 * x.length);
        return Math.round(x[Math.max(0, Math.min(x.length - 1, rank - 1))] * 10) / 10.0;
    }

    private static String fmt(double v) { return Double.isNaN(v) ? "?" : String.format(Locale.ROOT, "%.1f", v); }

    /** A {@code benchmark} entry (docs/NODE_PROTOCOL.md) plus the recipe extras. */
    private static JSONObject result(Recipe r, Bench b) {
        try {
            return new JSONObject().put("model", r.benchmarkModel).put("version", b.version).put("backend", b.backend)
                    .put("status", b.skipped.isEmpty() ? "works" : "tweaks").put("p50ms", percentile(b.runnerMs, 50))
                    .put("p95ms", percentile(b.runnerMs, 95)).put("notes", b.skipped.isEmpty() ? "recipe " + r.ref() : "recipe " + r.ref()
                            + "; fell back, skipped " + String.join("; ", b.skipped))
                    .put("samples", b.runnerMs.length).put("source", "recipe").put("recipe", r.id).put("recipeVersion", r.version)
                    .put("p50InvokeMs", percentile(b.invokeMs, 50)).put("p50TotalMs", percentile(b.totalMs, 50));
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    private static JSONObject failedResult(Recipe r, String why) {
        String version = "";
        for (Recipe.ModelSpec m : r.models) if (m.id.equals(r.benchmarkModel)) version = m.version;
        try {
            return new JSONObject().put("model", r.benchmarkModel).put("version", version).put("backend", JSONObject.NULL).put("status", "fails")
                    .put("p50ms", JSONObject.NULL).put("p95ms", JSONObject.NULL).put("notes", "recipe " + r.ref() + ": " + why)
                    .put("source", "recipe").put("recipe", r.id).put("recipeVersion", r.version);
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }
}
