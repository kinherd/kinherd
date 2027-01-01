// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sched;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.graphics.Bitmap;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Test;

import java.io.File;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

public class ModelSchedulerTest {
    private final AtomicLong now = new AtomicLong(1_000);
    private final AtomicInteger released = new AtomicInteger();
    private final List<String> events = Collections.synchronizedList(new ArrayList<>());
    private final Map<String, FakeRunner> runners = Collections.synchronizedMap(new LinkedHashMap<>());
    private ModelScheduler sched;

    static ModelPackage pkg(String id, int memoryMB) throws Exception {
        JSONObject o = new JSONObject().put("schema", 1).put("id", id).put("version", "3").put("task", "image-embedding")
                .put("file", "m.tflite").put("sha256", "0".repeat(64)).put("runtime", "litert")
                .put("accelerators", new JSONArray().put("gpu").put("cpu"))
                .put("input", new JSONObject().put("kind", "image").put("size", 4).put("preprocess", "resize").put("layout", "NHWC")
                        .put("dtype", "float32").put("mean", new JSONArray("[0,0,0]")).put("std", new JSONArray("[1,1,1]")))
                .put("output", new JSONObject().put("kind", "embedding").put("dim", 2))
                .put("memoryMB", memoryMB);
        return new ModelPackage(ModelManifest.parse(o.toString()), new File("/x/" + id), null);
    }

    /** Fake runner: optional gate to hold a run, optional load failure, counts loads/unloads. */
    final class FakeRunner implements ModelRunner {
        final String id;
        volatile CountDownLatch gate, started = new CountDownLatch(1);
        volatile boolean failLoad;
        int loads, unloads;
        FakeRunner(String id) { this.id = id; }
        @Override public void load() { if (failLoad) throw new IllegalStateException("no gpu"); loads++; }
        @Override public RunResult run(Bitmap b) throws Exception {
            started.countDown();
            if (gate != null) gate.await(5, TimeUnit.SECONDS);
            now.addAndGet(10);
            return RunResult.embedding(new float[]{1, 0});
        }
        @Override public void unload() { unloads++; }
        @Override public String backend() { return "fake-" + id; }
    }

    private FakeRunner runner(String id) { return runners.computeIfAbsent(id, FakeRunner::new); }

    private ModelScheduler make(int queue, long idleMs, int budget, ModelPackage... pkgs) {
        Map<String, ModelPackage> m = new LinkedHashMap<>();
        for (ModelPackage p : pkgs) m.put(p.id(), p);
        RunnerSelector sel = new RunnerSelector((p, acc) -> acc == ModelManifest.Accelerator.CPU ? runner(p.id()) : null);
        sched = new ModelScheduler(m, sel, new ModelScheduler.Options(queue, idleMs, budget), now::get,
                b -> released.incrementAndGet(), (id, msg) -> events.add(id + ": " + msg));
        return sched;
    }

    @After public void tearDown() { if (sched != null) sched.shutdown(); }

    private ModelScheduler.Outcome run(String id) throws Exception { return sched.submit(id, null).get(5, TimeUnit.SECONDS); }

    @Test public void lazyLoadsOnFirstRequest() throws Exception {
        make(2, 0, 1000, pkg("a", 100));
        assertEquals(ModelStatus.State.UNLOADED, sched.status("a").state);
        assertEquals(0, sched.usedMB());
        ModelScheduler.Outcome o = run("a");
        assertEquals("fake-a", o.backend);
        assertEquals(10, o.ms);
        assertEquals(ModelStatus.State.LOADED, sched.status("a").state);
        assertEquals(100, sched.usedMB());
        run("a");
        assertEquals(1, runner("a").loads);
        assertEquals(2, sched.status("a").runs);
        assertEquals(2, released.get());
        assertTrue(events.get(0).startsWith("a: loaded on fake-a (skipped gpu"));
    }

    @Test public void fullQueueIsRejected() throws Exception {
        make(1, 0, 1000, pkg("a", 100));
        runner("a").gate = new CountDownLatch(1);
        Future<?> running = sched.submit("a", null);
        assertTrue(runner("a").started.await(5, TimeUnit.SECONDS)); // worker busy
        Future<?> queued = sched.submit("a", null);                  // fills the queue of 1
        try { sched.submit("a", null); fail("expected QUEUE_FULL"); }
        catch (SchedulerException e) { assertEquals(SchedulerException.Reason.QUEUE_FULL, e.reason); }
        assertEquals(1, released.get()); // rejected image released immediately
        assertEquals(1, sched.status("a").queueDepth);
        runner("a").gate.countDown();
        running.get(5, TimeUnit.SECONDS);
        queued.get(5, TimeUnit.SECONDS);
        assertEquals(3, released.get());
    }

    @Test public void unknownModel() {
        make(1, 0, 1000);
        try { sched.submit("nope", null); fail(); }
        catch (SchedulerException e) { assertEquals(SchedulerException.Reason.UNKNOWN_MODEL, e.reason); }
    }

    @Test public void evictsLeastRecentlyUsedUnderBudget() throws Exception {
        make(2, 0, 1000, pkg("a", 400), pkg("b", 400), pkg("c", 400));
        run("a");
        now.addAndGet(100);
        run("b");
        now.addAndGet(100);
        run("a"); // a is now more recent than b
        assertEquals(800, sched.usedMB());
        run("c");  // needs 400: evicts b (LRU)
        assertEquals(ModelStatus.State.UNLOADED, sched.status("b").state);
        assertEquals(ModelStatus.State.LOADED, sched.status("a").state);
        assertEquals(ModelStatus.State.LOADED, sched.status("c").state);
        assertEquals(1, runner("b").unloads);
        assertEquals(800, sched.usedMB());
        assertTrue(events.contains("b: unloaded: evicted for c (memory budget)"));
    }

    @Test public void busyModelsAreNotEvicted() throws Exception {
        make(2, 0, 500, pkg("a", 400), pkg("b", 400));
        runner("a").gate = new CountDownLatch(1);
        Future<?> busy = sched.submit("a", null);
        assertTrue(runner("a").started.await(5, TimeUnit.SECONDS));
        try { run("b"); fail(); }
        catch (ExecutionException e) {
            assertEquals(SchedulerException.Reason.OVER_BUDGET, ((SchedulerException) e.getCause()).reason);
        }
        runner("a").gate.countDown();
        busy.get(5, TimeUnit.SECONDS);
        run("b"); // a is idle now and gets evicted
        assertEquals(ModelStatus.State.UNLOADED, sched.status("a").state);
        assertEquals(400, sched.usedMB());
    }

    @Test public void modelLargerThanBudgetFails() throws Exception {
        make(2, 0, 300, pkg("big", 400));
        try { run("big"); fail(); }
        catch (ExecutionException e) {
            assertEquals(SchedulerException.Reason.OVER_BUDGET, ((SchedulerException) e.getCause()).reason);
            assertTrue(sched.status("big").error.contains("needs 400 MB"));
        }
        assertEquals(0, sched.usedMB());
    }

    @Test public void idleModelsUnload() throws Exception {
        make(2, 60_000, 1000, pkg("a", 100), pkg("b", 100));
        run("a");
        now.addAndGet(30_000);
        run("b");
        assertEquals(0, sched.reapIdle());
        now.addAndGet(31_000);
        assertEquals(1, sched.reapIdle()); // a idle 61 s, b 31 s
        assertEquals(ModelStatus.State.UNLOADED, sched.status("a").state);
        assertEquals(ModelStatus.State.LOADED, sched.status("b").state);
        assertEquals(100, sched.usedMB());
        run("a"); // reloads lazily
        assertEquals(2, runner("a").loads);
    }

    @Test public void loadFailureIsReportedAndReleasesBudget() throws Exception {
        make(2, 0, 1000, pkg("a", 100));
        runner("a").failLoad = true;
        try { run("a"); fail(); }
        catch (ExecutionException e) {
            SchedulerException se = (SchedulerException) e.getCause();
            assertEquals(SchedulerException.Reason.LOAD_FAILED, se.reason);
            assertTrue(se.getMessage().contains("no gpu"));
        }
        assertEquals(ModelStatus.State.ERROR, sched.status("a").state);
        assertEquals(0, sched.usedMB());
        runner("a").failLoad = false;
        run("a");
        assertEquals(ModelStatus.State.LOADED, sched.status("a").state);
        assertNull(sched.status("a").error);
    }

    /** A model that runs one image and has {@code n} more waiting. */
    private List<Future<ModelScheduler.Outcome>> busyWith(int n) throws Exception {
        make(n, 0, 1000, pkg("a", 100));
        runner("a").gate = new CountDownLatch(1);
        List<Future<ModelScheduler.Outcome>> out = new ArrayList<>();
        out.add(sched.submit("a", null));
        assertTrue(runner("a").started.await(5, TimeUnit.SECONDS));
        for (int i = 0; i < n; i++) out.add(sched.submit("a", null));
        return out;
    }

    @Test public void shutdownRefusesWhatWaitsAndReleasesEveryImage() throws Exception {
        List<Future<ModelScheduler.Outcome>> f = busyWith(2);
        sched.shutdown();
        for (Future<?> waiting : f.subList(1, 3)) {
            try { waiting.get(1, TimeUnit.SECONDS); fail(); }
            catch (ExecutionException e) { assertEquals(SchedulerException.Reason.SHUTDOWN, ((SchedulerException) e.getCause()).reason); }
        }
        assertTrue(f.get(0).isDone());
        assertEquals(3, released.get());
    }

    @Test public void aTaskCancelledWhileItWaitsLeavesTheQueueAndReleasesItsImage() throws Exception {
        List<Future<ModelScheduler.Outcome>> f = busyWith(2);
        f.get(1).cancel(false);
        assertEquals(1, released.get());
        assertEquals(1, sched.status("a").queueDepth);
        Future<?> next = sched.submit("a", null); // its place is free
        runner("a").gate.countDown();
        next.get(5, TimeUnit.SECONDS);
        assertEquals(4, released.get());
        assertEquals(3, sched.status("a").runs); // the cancelled one never ran
    }

    @Test public void aRunningTasksImageIsReleasedAfterTheRunNotAtItsCancel() throws Exception {
        List<Future<ModelScheduler.Outcome>> f = busyWith(1);
        f.get(0).cancel(false);
        assertEquals(0, released.get());
        runner("a").gate.countDown();
        f.get(1).get(5, TimeUnit.SECONDS);
        assertEquals(2, released.get());
    }

    /** Cancels and a shutdown that meet the worker at any moment: every image exactly once, no future left open. */
    @Test public void everyImageIsReleasedOnceWhoeverEndsTheTask() throws Exception {
        for (int round = 0; round < 200; round++) {
            released.set(0);
            make(50, 0, 1000, pkg("a", 100));
            List<Future<?>> f = new ArrayList<>();
            for (int i = 0; i < 50; i++) f.add(sched.submit("a", null));
            Thread canceller = new Thread(() -> { for (Future<?> x : f) x.cancel(false); });
            canceller.start();
            if (round % 2 == 0) sched.shutdown();
            canceller.join();
            if (round % 2 == 1) sched.shutdown();
            for (Future<?> x : f) assertTrue(x.isDone());
            assertEquals(50, released.get());
        }
    }

    @Test public void shutdownUnloadsAndRejects() throws Exception {
        make(2, 0, 1000, pkg("a", 100));
        run("a");
        sched.shutdown();
        assertEquals(1, runner("a").unloads);
        assertEquals(0, sched.usedMB());
        try { sched.submit("a", null); fail(); }
        catch (SchedulerException e) { assertEquals(SchedulerException.Reason.SHUTDOWN, e.reason); }
    }
}
