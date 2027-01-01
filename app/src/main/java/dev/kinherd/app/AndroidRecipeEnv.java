// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.graphics.Bitmap;
import android.net.ConnectivityManager;

import dev.kinherd.app.config.ConfFile;
import dev.kinherd.app.config.ConfigEdits;
import dev.kinherd.app.model.PackageInstaller;
import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.recipe.DeviceFacts;
import dev.kinherd.app.recipe.Recipe;
import dev.kinherd.app.recipe.RecipeApplier;
import dev.kinherd.app.recipe.RecipeManager;
import dev.kinherd.app.runtime.LiteRtRunnerFactory;
import dev.kinherd.app.runtime.Timings;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.sched.RunStats;
import dev.kinherd.app.trust.TrustedPublishers;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.concurrent.TimeUnit;

/**
 * The Android side of {@link RecipeApplier.Env}: packages from the hub into app-internal storage, tweaks into the
 * recipe store, node.config into gateway.conf, a reload via {@link CoreHolder#reload}, and the benchmark on a
 * generated probe image through the running core's scheduler.
 */
final class AndroidRecipeEnv implements RecipeApplier.Env {
    private static final long RELOAD_WAIT_MS = 10 * 60_000L, RUN_WAIT_S = 120;

    private final Context app;
    private final RecipeManager manager;

    AndroidRecipeEnv(Context app, RecipeManager manager) { this.app = app; this.manager = manager; }

    /** The running core; waits while one is starting (a trust update or a list may reload it at any time). */
    private static GatewayCore core() throws Exception {
        GatewayCore c = CoreHolder.await(RELOAD_WAIT_MS);
        if (c == null) throw new IOException("gateway is not running");
        return c;
    }

    @Override public String flavor() { return LiteRtRunnerFactory.flavor(); }

    @Override public DeviceFacts device() { return DeviceFacts.of(NodeDevice.json(app)); }

    /**
     * The keys in gateway.conf now. Not the running core's copy: right after a Trust tap or a trust update the core
     * is still being replaced, and a recipe checked in that window must already see the new key.
     */
    @Override public TrustedPublishers publishers() {
        try {
            String t = ConfFile.read(new File(app.getExternalFilesDir(null), "gateway.conf"));
            org.json.JSONArray a = t.isEmpty() ? null : new org.json.JSONObject(t).optJSONArray("trustedPublishers");
            return a == null ? TrustedPublishers.NONE : TrustedPublishers.parse(a);
        } catch (Exception e) {
            GatewayCore c = CoreHolder.current();
            return c == null ? TrustedPublishers.NONE : c.config.trustedPublishers;
        }
    }

    @Override public String install(String id, String version) throws Exception {
        return new PackageInstaller(HubHttp.of(core()), CoreHolder.installedModels(app), this::publishers).install(id, version).note;
    }

    @Override public void saveTweaks(Recipe r, Recipe.ModelSpec m) {
        manager.store().putTweaks(m.id, m.tweaks("recipe " + r.ref()), r.signedBy, r.id);
    }

    @Override public String mergeConfig(Recipe r) throws Exception {
        File conf = new File(app.getExternalFilesDir(null), "gateway.conf");
        String vault = CoreHolder.vault(app).get();
        ConfigEdits.Edit[] out = new ConfigEdits.Edit[1];
        ConfFile.edit(conf, text -> { // under the gateway.conf lock: a Trust written meanwhile is kept
            out[0] = ConfigEdits.mergeRecipe(text, r.config, vault, android.os.Build.MODEL);
            return out[0].changed.isEmpty() ? null : out[0].text;
        });
        ConfigEdits.Edit e = out[0];
        return "config " + (e.changed.isEmpty() ? "unchanged" : String.join(", ", e.changed))
                + (e.ignored.isEmpty() ? "" : " (ignored " + String.join(", ", e.ignored) + ")");
    }

    static void writeAtomically(File f, String text) throws IOException { ConfFile.writeAtomically(f, text); }

    @Override public void reload() throws Exception {
        GatewayCore old = CoreHolder.current();
        if (!CoreHolder.reload(app)) throw new IOException("serving is turned off");
        CoreHolder.awaitReplaced(old, RELOAD_WAIT_MS);
    }

    @Override public RecipeApplier.Bench benchmark(String model, int warmup, int runs) throws Exception {
        GatewayCore c = core();
        try { return benchmark(c, model, warmup, runs); }
        catch (Exception e) {
            if (CoreHolder.current() == c) throw e;
            return benchmark(CoreHolder.awaitReplaced(c, RELOAD_WAIT_MS), model, warmup, runs); // a reload took the core away
        }
    }

    private static RecipeApplier.Bench benchmark(GatewayCore c, String model, int warmup, int runs) throws Exception {
        ModelScheduler s = c.scheduler;
        if (!s.has(model)) throw new Exception("model " + model + " is not installed");
        double[] invoke = new double[runs], runner = new double[runs], total = new double[runs];
        Map<String, double[]> stages = new LinkedHashMap<>();
        for (String k : RecipeApplier.Bench.STAGES) stages.put(k, new double[runs]);
        for (int i = -warmup; i < runs; i++) {
            Timings t = new Timings();
            Bitmap img = probe(i); // made before the clock starts: a real request's decode is not part of "total" either
            long t0 = System.nanoTime();
            ModelScheduler.Outcome o = s.submit(model, img, t).get(RUN_WAIT_S, TimeUnit.SECONDS);
            double wall = (System.nanoTime() - t0) / 1e6;
            if (i < 0) continue;
            Map<String, Double> ms = t.ms();
            for (Map.Entry<String, double[]> e : stages.entrySet()) e.getValue()[i] = ms.getOrDefault(e.getKey(), 0.0);
            invoke[i] = ms.getOrDefault(Timings.INVOKE, 0.0);
            runner[i] = ms.getOrDefault(Timings.RENDER, 0.0) + ms.getOrDefault(Timings.PACK, 0.0) + invoke[i]
                    + ms.getOrDefault(Timings.READOUT, 0.0) + ms.getOrDefault(Timings.POSTPROCESS, 0.0);
            total[i] = wall;
            if (o.backend == null) throw new Exception("no backend reported");
        }
        RunStats st = s.runStats(model);
        return new RecipeApplier.Bench(st.version, st.backend, st.skipped, invoke, runner, total, stages);
    }

    @Override public String benchmarkBlocked() {
        try { return dev.kinherd.app.lifecycle.ProtectionGate.NODE.backgroundWorkBlocked(60_000); }
        catch (InterruptedException e) { Thread.currentThread().interrupt(); return "interrupted"; }
    }

    @Override public String downloadBlocked() {
        GatewayCore c = CoreHolder.current();
        if (c == null || c.hubLink == null || c.hubLink.status().state != HubLink.State.CONNECTED) return "no connection to the hub";
        return app.getSystemService(ConnectivityManager.class).isActiveNetworkMetered() ? "the network is metered" : null;
    }

    /** A 640×480 colour gradient with a moving bar, so successive runs do not see identical pixels. */
    private static Bitmap probe(int seed) {
        int w = 640, h = 480;
        int[] px = new int[w * h];
        for (int y = 0; y < h; y++)
            for (int x = 0; x < w; x++) {
                int r = x * 255 / w, g = y * 255 / h, b = (Math.abs(x - (seed * 37 + 100) % w) < 24) ? 255 : (x + y + seed) & 0xff;
                px[y * w + x] = 0xff000000 | (r << 16) | (g << 8) | b;
            }
        return Bitmap.createBitmap(px, w, h, Bitmap.Config.ARGB_8888);
    }

    @Override public void send(String frame) { manager.send(frame); }

    @Override public void progress(Recipe r, String step) {
        manager.progress(r, step);
        CoreHolder.log(app).line("recipe " + r.ref() + ": " + step);
    }

    /** {@code GET {hub}/v1/recipes/match} with the node token. */
    String fetchRecipes() throws Exception {
        HubHttp.Answer r = HubHttp.of(core()).get("/v1/recipes/match");
        if (r.code != 200) throw new Exception("hub answered HTTP " + r.code);
        return r.body;
    }
}
