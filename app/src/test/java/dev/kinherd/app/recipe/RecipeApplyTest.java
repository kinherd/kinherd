// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.assertNull;

import dev.kinherd.app.trust.TestKeys;
import dev.kinherd.app.trust.TrustedPublishers;

import org.json.JSONObject;
import org.junit.Test;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicReference;

/** The recipe apply state machine (fake node environment) and the manager's auto-apply / outbox behaviour. */
public class RecipeApplyTest {
    static final String BODY = "\"schema\":1,\"id\":\"tv\",\"version\":2,\"title\":\"TV\",\"match\":{\"soc\":\"MT9638\"},"
            + "\"node\":{\"adapter\":\"android\",\"flavor\":\"nnapi\",\"config\":{\"memoryBudgetMB\":800,\"hub\":{\"url\":\"wss://evil\"}}},"
            + "\"models\":[{\"id\":\"effnet\",\"version\":\"1\",\"accelerators\":[\"npu\",\"cpu\"],\"tweaks\":{\"allowFp16\":false}}],"
            + "\"verify\":{\"benchmark\":{\"model\":\"effnet\",\"expect\":{\"p50InvokeMs\":\"<40\",\"p50TotalMs\":\"<2000\"}}}";

    static Recipe signed(String body) throws Exception { return Recipe.parse(TestKeys.sign("{" + body + "}")); }

    /** Records every step; benchmark timings configurable. */
    static final class FakeEnv implements RecipeApplier.Env {
        final List<String> calls = Collections.synchronizedList(new ArrayList<>()), sent = Collections.synchronizedList(new ArrayList<>());
        String flavor = "nnapi";
        double invoke = 21;
        String blocked; // benchmarkBlocked()
        Exception installError;
        volatile boolean trusting = true; // false: the publisher key is not trusted (yet)
        @Override public String flavor() { return flavor; }
        @Override public DeviceFacts device() { return RecipeMatchTest.TV; }
        @Override public TrustedPublishers publishers() { return trusting ? TestKeys.trusted() : TrustedPublishers.NONE; }
        Runnable duringInstall = () -> {};
        @Override public String install(String id, String version) throws Exception {
            calls.add("install " + id + " " + version);
            duringInstall.run();
            if (installError != null) throw installError;
            return "installed " + id + " v" + version;
        }
        @Override public void saveTweaks(Recipe r, Recipe.ModelSpec m) {
            try { calls.add("tweaks " + m.id + " " + dev.kinherd.app.trust.CanonicalJson.write(dev.kinherd.app.trust.CanonicalJson.parse(m.tweaks("recipe " + r.ref()).toString()))); }
            catch (Exception e) { throw new RuntimeException(e); }
        }
        @Override public String mergeConfig(Recipe r) { calls.add("config " + r.config.length()); return "config memoryBudgetMB"; }
        java.io.IOException reloadError;
        @Override public void reload() throws java.io.IOException { calls.add("reload"); if (reloadError != null) throw reloadError; }
        boolean withStages;
        Runnable duringBenchmark = () -> {};
        @Override public RecipeApplier.Bench benchmark(String model, int warmup, int runs) {
            calls.add("bench " + model + " " + warmup + "+" + runs);
            duringBenchmark.run();
            double[] inv = new double[runs], run = new double[runs], tot = new double[runs];
            for (int i = 0; i < runs; i++) { inv[i] = invoke + i * 0.1; run[i] = inv[i] + 5; tot[i] = inv[i] + 30; }
            if (!withStages) return new RecipeApplier.Bench("1", "nnapi:mtk-mdla_shim", List.of(), inv, run, tot);
            java.util.Map<String, double[]> st = new java.util.LinkedHashMap<>();
            double[] rd = new double[runs], q = new double[runs];
            for (int i = 0; i < runs; i++) rd[i] = 1400 + i;
            st.put("readout", rd); st.put("invoke", inv); st.put("queue", q); st.put("bogus", q);
            return new RecipeApplier.Bench("1", "litert-gpu", List.of(), inv, run, tot, st);
        }
        @Override public String benchmarkBlocked() { return blocked; }
        volatile String noDownload, offline; // startBlocked()
        volatile dev.kinherd.app.node.HubLink link; // null: tests without a real link
        volatile Runnable duringCheck = () -> {}; // runs after startBlocked() has made up its mind
        @Override public String startBlocked(boolean downloads) {
            String s = offline != null ? offline : link != null && !link.ready() ? "no connection to the hub" : downloads ? noDownload : null;
            duringCheck.run();
            return s;
        }
        long installs() {
            synchronized (calls) { return calls.stream().filter(c -> c.equals("install effnet 1")).count(); } // the worker may add meanwhile
        }
        Runnable onSend = () -> {};
        @Override public void send(String frame) { sent.add(frame); onSend.run(); }
        @Override public void progress(Recipe r, String step) {}
        JSONObject sent(String type) throws Exception {
            synchronized (sent) {
                for (String s : sent) { JSONObject o = new JSONObject(s); if (type.equals(o.optString("type"))) return o; }
            }
            return null;
        }
    }

    /** Provision requests (docs/PROVISION.md): an add-on recipe installs its packages but never merges node.config. */
    @Test public void addOnRecipeSkipsTheNodeConfigAndNamesTheRequest() throws Exception {
        FakeEnv env = new FakeEnv();
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(signed(BODY), "req-1");
        assertEquals(o.notes, RecipeApplier.APPLIED, o.status);
        assertTrue(env.calls.toString(), env.calls.contains("install effnet 1"));
        for (String c : env.calls) assertFalse("config merged by an add-on: " + env.calls, c.startsWith("config"));
        assertTrue(o.notes, o.notes.contains("node config not applied (add-on recipe)"));
        assertTrue(o.notes, o.notes.contains("tweaks not applied (add-on recipe)"));
        for (String c : env.calls) assertFalse("tweaks saved by an add-on: " + env.calls, c.startsWith("tweaks"));
        assertEquals("req-1", env.sent("recipeStatus").getString("request"));
        assertFalse(new RecipeApplier(new FakeEnv()).apply(signed(BODY)).notes.contains("add-on")); // a plain apply still merges
    }

    @Test public void provisionListAppliesAddOnsOnlyWithTheOwnersConsentOncePerRequest() throws Exception {
        FakeEnv env = new FakeEnv();
        ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        long[] now = {1_000_000};
        RecipeManager m = new RecipeManager(store, () -> env, () -> false, worker, () -> now[0]); // automatic recipes off
        String phone = TestKeys.sign("{" + BODY.replace("\"id\":\"tv\"", "\"id\":\"phone\"").replace("MT9638", "Tensor") + "}");
        String frame = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "," + phone + "],"
                + "\"provision\":[{\"request\":\"req-1\",\"recipe\":\"tv\",\"version\":2},{\"request\":\"req-3\",\"recipe\":\"tv\",\"version\":2},"
                + "{\"request\":\"req-2\",\"recipe\":\"phone\",\"version\":2},{\"request\":\"req-4\",\"recipe\":\"absent\",\"version\":1},"
                + "{\"request\":\"bad id!\",\"recipe\":\"tv\",\"version\":2}]}";
        m.message(null, "recipes", frame); // the hub alone: nothing is applied without the owner's opt-in on this device
        drain(worker);
        assertEquals(0, env.calls.size());
        store.consent("req-1", "tv@2");
        store.consent("req-3", "tv@2"); // a second request for the same recipe gets its own apply and status
        store.consent("req-2", "phone@2");
        store.consent("req-4", "absent@1");
        store.consent("req-5", "tv@1"); // consented to another version: the hub's v2 is not it
        m.message(null, "recipes", frame.replace("]}", ",{\"request\":\"req-5\",\"recipe\":\"tv\",\"version\":2}]}"));
        drain(worker);
        assertEquals(RecipeApplier.APPLIED, store.outcome(RecipeManager.addOnKey("req-1", "tv")).status);
        assertEquals(RecipeApplier.APPLIED, store.outcome(RecipeManager.addOnKey("req-3", "tv")).status);
        assertEquals(2, env.calls.stream().filter(c -> c.equals("install effnet 1")).count());
        m.message(null, "recipes", frame); // pushed again after both completed: not applied again
        drain(worker);
        assertEquals(2, env.calls.stream().filter(c -> c.equals("install effnet 1")).count());
        assertEquals(null, store.outcome("tv")); // the device's own recipe list is untouched (auto off)
        assertEquals(null, store.outcome(RecipeManager.addOnKey("req-2", "phone"))); // does not match this device
        assertEquals(null, store.outcome(RecipeManager.addOnKey("req-4", "absent"))); // not in the frame
        assertEquals(null, store.outcome(RecipeManager.addOnKey("req-5", "tv")));
        for (String c : env.calls) assertFalse("config or tweaks set by an add-on: " + env.calls, c.startsWith("config") || c.startsWith("tweaks"));
        // a failed add-on is tried again after a wait; a withdrawn one never again
        env.installError = new java.io.IOException("network down");
        store.consent("req-6", "tv@2");
        String f6 = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "],\"provision\":[{\"request\":\"req-6\",\"recipe\":\"tv\",\"version\":2}]}";
        m.message(null, "recipes", f6);
        drain(worker);
        assertEquals(RecipeApplier.FAILED, store.outcome(RecipeManager.addOnKey("req-6", "tv")).status);
        env.installError = null;
        m.message(null, "recipes", f6);
        drain(worker);
        assertEquals(RecipeApplier.FAILED, store.outcome(RecipeManager.addOnKey("req-6", "tv")).status);
        now[0] += 60_000;
        m.message(null, "recipes", f6);
        drain(worker);
        assertEquals(RecipeApplier.APPLIED, store.outcome(RecipeManager.addOnKey("req-6", "tv")).status);
        // a permanent failure (here: the benchmark misses its expectation) is not retried at every push
        env.invoke = 500;
        store.consent("req-7", "tv@2");
        String f7 = f6.replace("req-6", "req-7");
        m.message(null, "recipes", f7);
        drain(worker);
        assertEquals(RecipeApplier.FAILED, store.outcome(RecipeManager.addOnKey("req-7", "tv")).status);
        int benches = (int) env.calls.stream().filter(c -> c.startsWith("bench")).count();
        m.message(null, "recipes", f7);
        drain(worker);
        assertEquals(benches, env.calls.stream().filter(c -> c.startsWith("bench")).count());
        env.invoke = 21;
        // withdrawn while queued: it never runs and leaves nothing behind
        store.consent("req-8", "tv@2");
        java.util.concurrent.CountDownLatch hold = new java.util.concurrent.CountDownLatch(1);
        worker.execute(() -> { try { hold.await(); } catch (InterruptedException ignored) {} }); // the worker is busy
        m.message(null, "recipes", f6.replace("req-6", "req-8"));
        store.withdraw("req-8");
        int calls = env.calls.size();
        hold.countDown();
        drain(worker);
        assertEquals(calls, env.calls.size());
        assertNull(store.outcome(RecipeManager.addOnKey("req-8", "tv")));
        store.withdraw("req-6");
        assertNull(store.outcome(RecipeManager.addOnKey("req-6", "tv")));
        int before = env.calls.size();
        m.message(null, "recipes", f6);
        drain(worker);
        assertEquals(before, env.calls.size());
        worker.shutdownNow();
    }

    @Test public void pausedNodeAppliesWithoutBenchmarking() throws Exception {
        FakeEnv env = new FakeEnv();
        env.blocked = "on battery";
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(signed(BODY));
        assertEquals(o.notes, RecipeApplier.APPLIED, o.status);
        assertTrue(o.notes, o.notes.contains("benchmark effnet postponed (paused: on battery)"));
        for (String c : env.calls) assertFalse("benchmarked while paused: " + env.calls, c.startsWith("bench"));
        assertEquals(null, env.sent("benchmark")); // nothing loaded, nothing reported
    }

    @Test public void notesBreakTheBenchmarkDownByStage() throws Exception {
        FakeEnv env = new FakeEnv();
        env.withStages = true;
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(signed(BODY));
        assertEquals(o.notes, RecipeApplier.APPLIED, o.status);
        // pipeline order whatever the env's order, unknown stages dropped
        assertTrue(o.notes, o.notes.contains("(10 runs; p50 queue 0.0, invoke 21.4, readout 1404.0 ms)"));
    }

    @Test public void notesWithoutStagesKeepTheirShape() throws Exception {
        RecipeApplier.Outcome o = new RecipeApplier(new FakeEnv()).apply(signed(BODY));
        assertTrue(o.notes, o.notes.contains(" ms (10 runs)"));
    }

    @Test public void happyPathAppliesAndReports() throws Exception {
        FakeEnv env = new FakeEnv();
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(signed(BODY));
        assertEquals(o.notes, RecipeApplier.APPLIED, o.status);
        assertEquals(List.of("install effnet 1", "tweaks effnet {\"accelerators\":[\"npu\",\"cpu\"],\"allowFp16\":false,\"source\":\"recipe tv@2\"}",
                "config 2", "reload", "bench effnet 1+10"), env.calls);
        JSONObject st = env.sent("recipeStatus");
        assertEquals("tv", st.getString("recipe"));
        assertEquals(2, st.getInt("version"));
        assertEquals("applied", st.getString("status"));
        assertTrue(st.getString("notes"), st.getString("notes").contains("p50InvokeMs 21.4 (want <40)"));
        JSONObject b = env.sent("benchmark").getJSONArray("results").getJSONObject(0);
        assertEquals("effnet", b.getString("model"));
        assertEquals("works", b.getString("status"));
        assertEquals(10, b.getInt("samples"));
        assertEquals("tv", b.getString("recipe"));
        assertEquals(21.4, b.getDouble("p50InvokeMs"), 1e-9);
    }

    @Test public void flavorMismatchIsSkippedBeforeTouchingAnything() throws Exception {
        FakeEnv env = new FakeEnv();
        env.flavor = "litert2";
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(signed(BODY));
        assertEquals(RecipeApplier.SKIPPED, o.status);
        assertTrue(o.notes, o.notes.startsWith("needs flavor nnapi"));
        assertTrue(env.calls.isEmpty());
        assertEquals("skipped", env.sent("recipeStatus").getString("status"));
    }

    @Test public void badSignatureFails() throws Exception {
        FakeEnv env = new FakeEnv();
        String tampered = TestKeys.sign("{" + BODY + "}").replace("\"memoryBudgetMB\":800", "\"memoryBudgetMB\":9000");
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(Recipe.parse(tampered));
        assertEquals(RecipeApplier.FAILED, o.status);
        assertTrue(o.notes, o.notes.startsWith("signature: "));
        assertTrue(env.calls.isEmpty());
        assertEquals(RecipeApplier.FAILED, new RecipeApplier(env).apply(Recipe.parse("{" + BODY + "}")).status); // unsigned
    }

    @Test public void notMatchingThisDeviceIsSkipped() throws Exception {
        RecipeApplier.Outcome o = new RecipeApplier(new FakeEnv()).apply(signed(BODY.replace("MT9638", "Tensor")));
        assertEquals(RecipeApplier.SKIPPED, o.status);
        assertTrue(o.notes.contains("soc"));
    }

    @Test public void installFailureStopsAndFails() throws Exception {
        FakeEnv env = new FakeEnv();
        env.installError = new Exception("manifest.json signature does not verify");
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(signed(BODY));
        assertEquals(RecipeApplier.FAILED, o.status);
        assertTrue(o.notes.startsWith("package effnet v1: manifest.json signature"));
        assertFalse(env.calls.contains("reload"));
    }

    @Test public void missedExpectationFailsButStillReportsTheBenchmark() throws Exception {
        FakeEnv env = new FakeEnv();
        env.invoke = 55;
        RecipeApplier.Outcome o = new RecipeApplier(env).apply(signed(BODY));
        assertEquals(RecipeApplier.FAILED, o.status);
        assertTrue(o.notes, o.notes.contains("expectation not met: p50InvokeMs 55.4 (want <40)"));
        assertTrue(env.sent("benchmark") != null);
    }

    @Test public void managerAutoAppliesOncePerVersionAndQueuesFramesUntilWelcome() throws Exception {
        FakeEnv env = new FakeEnv();
        ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        List<String> outbound = Collections.synchronizedList(new ArrayList<>());
        RecipeApplier.Env relay = new RecipeApplier.Env() { // the Android env sends through the manager; mimic that
            RecipeManager m;
            @Override public String flavor() { return env.flavor(); }
            @Override public DeviceFacts device() { return env.device(); }
            @Override public TrustedPublishers publishers() { return env.publishers(); }
            @Override public String install(String id, String v) throws Exception { return env.install(id, v); }
            @Override public void saveTweaks(Recipe r, Recipe.ModelSpec s) { env.saveTweaks(r, s); }
            @Override public String mergeConfig(Recipe r) { return env.mergeConfig(r); }
            @Override public void reload() throws java.io.IOException { env.reload(); }
            @Override public RecipeApplier.Bench benchmark(String model, int w, int n) { return env.benchmark(model, w, n); }
            @Override public void send(String frame) { outbound.add(frame); }
            @Override public void progress(Recipe r, String s) {}
        };
        RecipeManager m = new RecipeManager(store, () -> relay, () -> true, worker, System::currentTimeMillis);
        String frame = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "," + TestKeys.sign("{" + BODY.replace("\"id\":\"tv\"", "\"id\":\"phone\"").replace("MT9638", "Tensor") + "}") + "]}";
        m.message(null, "recipes", frame);
        m.message(null, "recipes", frame); // pushed again (e.g. after the reload's reconnect): not applied twice
        drain(worker);
        assertEquals(1, env.calls.stream().filter(c -> c.equals("reload")).count());
        assertEquals("applied", store.outcome("tv").status);
        assertEquals(null, store.outcome("phone")); // does not match this device
        assertEquals(1, m.entries().stream().filter(e -> e.mismatch == null).count());
        assertTrue(m.describe(), m.describe().contains("1 recipe(s) from the hub do not match"));
        // a tap re-applies
        assertTrue(m.apply("tv"));
        drain(worker);
        assertEquals(2, env.calls.stream().filter(c -> c.equals("reload")).count());
        // outbox: frames sent while no link is up wait for the welcome
        m.send("{\"type\":\"recipeStatus\"}");
        assertTrue(m.describe().contains("1 message(s) waiting"));
        worker.shutdownNow();
    }

    static void drain(ScheduledExecutorService w) throws Exception {
        for (int i = 0; i < 3; i++) w.submit(() -> {}).get(5, TimeUnit.SECONDS);
    }

    /** A recipe refused because its key was not trusted is applied again once the key is trusted (A3-02). */
    @Test public void aRecipeRefusedForAnUntrustedKeyIsRetriedAfterTrust() throws Exception {
        FakeEnv env = new FakeEnv();
        env.trusting = false;
        ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        RecipeManager m = new RecipeManager(store, () -> env, () -> true, worker, System::currentTimeMillis);
        m.message(null, "recipes", "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
        drain(worker);
        RecipeStore.Outcome failed = store.outcome("tv");
        assertEquals(RecipeApplier.FAILED, failed.status);
        assertTrue(failed.notes, failed.notes.contains("untrusted key"));
        assertTrue(RecipeManager.untrustedKey(failed));
        m.message(null, "recipes", "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
        drain(worker);
        assertFalse("auto-apply does not retry the same version by itself", env.calls.contains("reload"));

        env.trusting = true; // the person tapped Trust
        m.trustChanged();
        drain(worker);
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
        assertTrue(env.calls.contains("reload"));
        worker.shutdownNow();
    }

    /** A trust update and a revocation list act while a package still downloads, in the order they came. */
    @Test(timeout = 20_000) public void listsActDuringADownloadAndTheRecipeTheyForbidIsRefused() throws Exception {
        FakeEnv env = new FakeEnv();
        ScheduledExecutorService lists = Executors.newSingleThreadScheduledExecutor(), worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        RecipeManager m = new RecipeManager(store, () -> env, () -> true, lists, worker, System::currentTimeMillis);
        List<String> frames = Collections.synchronizedList(new ArrayList<>());
        CountDownLatch downloading = new CountDownLatch(1), finish = new CountDownLatch(1);
        AtomicReference<String> revoked = new AtomicReference<>();
        m.setRevokedCheck(r -> revoked.get());
        m.setTrustHandler(t -> frames.add("trust"));
        m.setRevocationHandler(t -> { frames.add("list"); revoked.set(RecipeStore.REVOKED_BY_LIST + 4); });
        env.duringInstall = () -> { downloading.countDown(); await(finish); };
        m.message(null, "recipes", "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
        await(downloading);
        m.message(null, "trust", "{}");
        m.message(null, "revocations", "{}");
        drain(lists);
        assertEquals(List.of("trust", "list"), frames); // the download is still running
        finish.countDown();
        drain(worker);
        assertEquals(List.of("install effnet 1"), env.calls); // no tweaks, no config, no reload
        assertEquals(RecipeStore.REVOKED, store.outcome("tv").status);
        assertEquals(RecipeStore.REVOKED, env.sent("recipeStatus").getString("status"));
        lists.shutdownNow();
        worker.shutdownNow();
    }

    /** A recipe never starts before the trust frame that came ahead of it is done. */
    @Test(timeout = 20_000) public void aRecipeWaitsForTheTrustFrameBeforeIt() throws Exception {
        FakeEnv env = new FakeEnv();
        env.trusting = false;
        ScheduledExecutorService lists = Executors.newSingleThreadScheduledExecutor(), worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        RecipeManager m = new RecipeManager(store, () -> env, () -> true, lists, worker, System::currentTimeMillis);
        CountDownLatch go = new CountDownLatch(1);
        m.setTrustHandler(t -> { await(go); env.trusting = true; });
        m.message(null, "trust", "{}");
        m.message(null, "recipes", "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
        drain(worker);
        assertTrue(m.apply("tv")); // a tap waits as well
        drain(worker);
        assertTrue(env.calls.toString(), env.calls.isEmpty());
        go.countDown();
        drain(lists);
        drain(worker);
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
        lists.shutdownNow();
        worker.shutdownNow();
    }

    /** After every welcome the hub sends trust, lists, recipes: a retry that is due waits for all three. */
    @Test(timeout = 20_000) public void aRetryThatIsDueWaitsForTheListsOfANewWelcome() throws Exception {
        for (boolean byKey : new boolean[]{true, false}) {
            FakeEnv env = new FakeEnv();
            long[] now = {1_000_000_000};
            ScheduledExecutorService lists = Executors.newSingleThreadScheduledExecutor(), worker = Executors.newSingleThreadScheduledExecutor();
            RecipeStore store = new RecipeStore(null);
            AtomicReference<String> revoked = new AtomicReference<>();
            RecipeManager m = new RecipeManager(store, () -> env, () -> true, lists, worker, () -> now[0]);
            m.setRevokedCheck(r -> revoked.get());
            m.setTrustHandler(t -> { if (byKey) env.trusting = false; });
            m.setRevocationHandler(t -> { if (!byKey) revoked.set(RecipeStore.REVOKED_BY_LIST + 4); });
            String recipes = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}";
            env.installError = new java.io.IOException("connection reset");
            m.welcomed(null);
            m.message(null, "recipes", recipes);
            settle(lists, worker);
            assertEquals(1, env.installs());
            env.installError = null;
            env.calls.clear();
            now[0] += 3600_000;
            m.welcomed(null);
            m.trustChanged(); // whatever else looks for due recipes now
            settle(lists, worker);
            assertEquals(List.of(), env.calls);
            m.message(null, "trust", "{}");
            m.message(null, "revocations", "{}");
            m.message(null, "recipes", recipes);
            settle(lists, worker);
            assertEquals(List.of(), env.calls); // no install, no tweaks, no config
            lists.shutdownNow();
            worker.shutdownNow();
        }
    }

    /** Two recipes are due and the link comes back while the first downloads: the second waits for the new lists. */
    @Test(timeout = 20_000) public void aRecipeBehindADownloadWaitsForTheListsOfANewWelcome() throws Exception {
        for (String change : new String[]{"key", "list", "none"}) {
            FakeEnv env = new FakeEnv();
            ScheduledExecutorService lists = Executors.newSingleThreadScheduledExecutor(), worker = Executors.newSingleThreadScheduledExecutor();
            RecipeStore store = new RecipeStore(null);
            AtomicReference<String> revoked = new AtomicReference<>();
            RecipeManager m = new RecipeManager(store, () -> env, () -> true, lists, worker, System::currentTimeMillis);
            m.setRevokedCheck(r -> r.id.equals("second") ? revoked.get() : null);
            m.setTrustHandler(t -> { if (change.equals("key")) env.trusting = false; });
            m.setRevocationHandler(t -> { if (change.equals("list")) revoked.set(RecipeStore.REVOKED_BY_LIST + 4); });
            String recipes = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + ","
                    + TestKeys.sign("{" + BODY.replace("\"id\":\"tv\"", "\"id\":\"second\"") + "}") + "]}";
            CountDownLatch downloading = new CountDownLatch(1), finish = new CountDownLatch(1);
            env.duringInstall = () -> { downloading.countDown(); await(finish); };
            m.welcomed(null);
            m.message(null, "recipes", recipes);
            await(downloading);
            drain(lists); // the first can download before the second is queued
            assertEquals("queued", m.activity("second"));
            m.welcomed(null);
            finish.countDown();
            settle(lists, worker);
            assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
            assertEquals(1, env.installs());
            assertNull(store.outcome("second"));
            assertNull(m.activity("second"));
            env.calls.clear();
            m.message(null, "trust", "{}");
            m.message(null, "revocations", "{}");
            m.message(null, "recipes", recipes);
            settle(lists, worker);
            assertEquals(change, change.equals("none") ? 1 : 0, env.installs());
            if (change.equals("none")) assertEquals(RecipeApplier.APPLIED, store.outcome("second").status);
            else assertEquals(List.of(), env.calls);
            lists.shutdownNow();
            worker.shutdownNow();
        }
    }

    /** The lists come in just while the worker puts a recipe back: no later frame would start it. */
    @Test(timeout = 20_000) public void aRecipePutBackWhileTheListsArriveIsStillApplied() throws Exception {
        FakeEnv env = new FakeEnv();
        ScheduledExecutorService lists = Executors.newSingleThreadScheduledExecutor(), worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        RecipeManager m = new RecipeManager(store, () -> env, () -> true, lists, worker, System::currentTimeMillis);
        String recipes = "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + ","
                + TestKeys.sign("{" + BODY.replace("\"id\":\"tv\"", "\"id\":\"second\"") + "}") + "]}";
        CountDownLatch queued = new CountDownLatch(1);
        env.duringInstall = () -> await(queued);
        env.duringBenchmark = () -> {
            env.duringBenchmark = () -> {};
            env.offline = "no connection to the hub";
            env.duringCheck = () -> {
                env.duringCheck = () -> {};
                env.offline = null;
                m.message(null, "recipes", recipes);
                try { drain(lists); } catch (Exception e) { throw new IllegalStateException(e); }
            };
        };
        m.message(null, "recipes", recipes);
        drain(lists);
        queued.countDown();
        settle(lists, worker);
        assertEquals(RecipeApplier.APPLIED, store.outcome("second").status);
        lists.shutdownNow();
        worker.shutdownNow();
    }

    /** The lists thread is behind: what it still has to do before a trust frame does not see the recipes after it. */
    @Test(timeout = 20_000) public void recipesAreNotSeenBeforeTheTrustFrameAheadOfThem() throws Exception {
        FakeEnv env = new FakeEnv();
        ScheduledExecutorService lists = Executors.newSingleThreadScheduledExecutor(), worker = Executors.newSingleThreadScheduledExecutor();
        RecipeManager m = new RecipeManager(new RecipeStore(null), () -> env, () -> true, lists, worker, System::currentTimeMillis);
        CountDownLatch busy = new CountDownLatch(1);
        m.setTrustHandler(t -> { try { drain(worker); } catch (Exception e) { throw new IllegalStateException(e); } env.trusting = false; });
        lists.execute(() -> await(busy));
        m.trustChanged();
        m.message(null, "trust", "{}");
        m.message(null, "recipes", "{\"type\":\"recipes\",\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
        busy.countDown();
        settle(lists, worker);
        assertEquals(List.of(), env.calls);
        lists.shutdownNow();
        worker.shutdownNow();
    }

    private static void settle(ScheduledExecutorService lists, ScheduledExecutorService worker) throws Exception {
        for (int i = 0; i < 2; i++) { drain(lists); drain(worker); }
    }

    /** What changes after the last check before the tweaks is seen when the outcome is recorded. */
    @Test public void aKeyOrListThatChangesDuringTheReloadUndoesTheRecipe() throws Exception {
        for (boolean list : new boolean[]{true, false}) {
            RecipeStore store = new RecipeStore(null);
            AtomicReference<String> revoked = new AtomicReference<>();
            FakeEnv env = new FakeEnv();
            ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
            store.putTweaks("effnet", dev.kinherd.app.model.ModelTweaks.fromJson(new JSONObject("{\"allowFp16\":false}")), "k", "tv");
            store.putTweaks("other", dev.kinherd.app.model.ModelTweaks.fromJson(new JSONObject("{\"allowFp16\":false}")), "k", "another");
            env.duringBenchmark = () -> { if (list) revoked.set(RecipeStore.REVOKED_BY_LIST + 4); else env.trusting = false; };
            RecipeManager m = new RecipeManager(store, () -> env, () -> true, worker, System::currentTimeMillis);
            m.setRevokedCheck(r -> revoked.get());
            m.offer("{\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
            drain(worker);
            assertEquals(RecipeStore.REVOKED, store.outcome("tv").status);
            assertEquals(java.util.Set.of("other"), store.tweaks().keySet());
            assertTrue(m.describe(), m.describe().contains("1 message(s) waiting")); // the hub is told after "applied"
            worker.shutdownNow();
        }
    }

    /** The key is trusted between the refusal and its record: nobody else would start the recipe again. */
    @Test public void aRefusalThatTrustOvertookIsAppliedAfterAll() throws Exception {
        FakeEnv env = new FakeEnv();
        env.trusting = false;
        env.onSend = () -> env.trusting = true;
        ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        RecipeManager m = new RecipeManager(store, () -> env, () -> true, worker, System::currentTimeMillis);
        m.offer("{\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
        drain(worker);
        drain(worker);
        assertEquals(RecipeApplier.APPLIED, store.outcome("tv").status);
        worker.shutdownNow();
    }

    static void await(CountDownLatch l) {
        try { assertTrue(l.await(10, TimeUnit.SECONDS)); } catch (InterruptedException e) { throw new IllegalStateException(e); }
    }

    @Test public void withoutAutomaticRecipesTrustOnlyClearsTheStaleFailure() throws Exception {
        FakeEnv env = new FakeEnv();
        env.trusting = false;
        ScheduledExecutorService worker = Executors.newSingleThreadScheduledExecutor();
        RecipeStore store = new RecipeStore(null);
        RecipeManager m = new RecipeManager(store, () -> env, () -> false, worker, System::currentTimeMillis);
        m.offer("{\"recipes\":[" + TestKeys.sign("{" + BODY + "}") + "]}");
        assertTrue(m.apply("tv")); // a tap before Trust
        drain(worker);
        assertTrue(RecipeManager.untrustedKey(store.outcome("tv")));
        store.record("other", 1, RecipeApplier.FAILED, "package x v1: HTTP 500", 0, dev.kinherd.app.trust.Ed25519.keyId(TestKeys.PUBLIC)); // a different failure stays
        env.trusting = true;
        m.trustChanged();
        drain(worker);
        assertEquals(null, store.outcome("tv")); // shown as not applied: Apply works now
        assertEquals(RecipeApplier.FAILED, store.outcome("other").status);
        assertFalse(env.calls.contains("reload"));
        worker.shutdownNow();
    }
}
