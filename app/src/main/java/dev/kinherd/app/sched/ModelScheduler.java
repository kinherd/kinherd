// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.sched;

import android.graphics.Bitmap;

import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.runtime.Timings;

import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Callable;
import java.util.concurrent.Future;
import java.util.concurrent.FutureTask;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ThreadPoolExecutor;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.locks.ReentrantLock;
import java.util.function.Consumer;

/**
 * Runs model inferences. Each model has its own single worker thread and a bounded queue (a full queue is rejected
 * with {@link SchedulerException.Reason#QUEUE_FULL}, i.e. HTTP 429, instead of piling up work). Models load lazily on
 * their first request, unload after {@code idleUnloadMs} without use ({@link #reapIdle()}), and share a memory budget:
 * before a model loads, least-recently-used idle models are unloaded until its {@code memoryMB} fits.
 *
 * <p>Thread-safety: a slot's runner is only touched while holding that slot's lock (its worker holds it for a run;
 * eviction and idle unload only {@code tryLock} it, so a busy model is never unloaded). Budget bookkeeping is guarded
 * by the scheduler's monitor.
 */
public final class ModelScheduler {

    /** Tunables (see gateway.conf: queueSize, idleUnloadMinutes, memoryBudgetMB). */
    public static final class Options {
        public final int queueSize;
        public final long idleUnloadMs;
        public final int memoryBudgetMB;

        public Options(int queueSize, long idleUnloadMs, int memoryBudgetMB) {
            this.queueSize = queueSize; this.idleUnloadMs = idleUnloadMs; this.memoryBudgetMB = memoryBudgetMB;
        }
    }

    /** A completed run. {@code ms} covers queueing, any model load, and inference. */
    public static final class Outcome {
        public final RunResult result;
        public final String backend;
        public final long ms;
        /** Where the time went: queue, load (first run only), then the runner's render / pack / invoke / postprocess. */
        public final Timings timings;

        Outcome(RunResult result, String backend, long ms, Timings timings) {
            this.result = result; this.backend = backend; this.ms = ms; this.timings = timings;
        }
    }

    /** Receives lifecycle events (logging). */
    public interface Listener {
        void event(String modelId, String message);
    }

    private final class Slot {
        final ModelPackage pkg;
        final ThreadPoolExecutor worker;
        final ReentrantLock lock = new ReentrantLock();
        volatile ModelStatus.State state = ModelStatus.State.UNLOADED;
        volatile String backend, error;
        volatile long lastUsed, runs, failures;
        /** Accelerators skipped on the last successful load ("gpu: …"), empty when the first preference won. */
        volatile List<String> skipped = Collections.emptyList();
        volatile long loads;
        /** Recent runner times (ms) on the current backend, a ring of {@link #RECENT_RUNS}; guarded by the array. */
        final double[] recent = new double[RECENT_RUNS];
        int recentN, recentPos;
        ModelRunner runner; // guarded by lock

        Slot(ModelPackage pkg) {
            this.pkg = pkg;
            worker = new ThreadPoolExecutor(1, 1, 0, TimeUnit.MILLISECONDS, new LinkedBlockingQueue<>(opts.queueSize),
                    r -> { Thread t = new Thread(r, "model-" + pkg.id()); t.setDaemon(true); return t; });
        }

        int mem() { return pkg.manifest.memoryMB; }
    }

    /**
     * One submitted run. Either the worker takes it, and the image is released after the run, or the task ends before
     * that (cancelled after the caller's timeout, refused at shutdown): then it leaves the queue and the image is
     * released at once. {@link #taken} decides between the two, so the image is never released twice or during a run.
     */
    private final class Task extends FutureTask<Outcome> {
        private final Slot slot;
        private final Bitmap image;
        private final AtomicBoolean taken = new AtomicBoolean(), released = new AtomicBoolean();

        Task(Slot slot, Bitmap image, Callable<Outcome> run) { super(run); this.slot = slot; this.image = image; }

        @Override public void run() {
            if (!taken.compareAndSet(false, true)) return;
            try { super.run(); } finally { releaseImage(); } // here when a cancel came between the two lines
        }

        @Override protected void done() {
            if (!taken.compareAndSet(false, true)) return;
            slot.worker.remove(this);
            releaseImage();
        }

        // released before the caller gets the answer
        @Override protected void set(Outcome o) { releaseImage(); super.set(o); }
        @Override protected void setException(Throwable t) { releaseImage(); super.setException(t); }

        void releaseImage() { if (released.compareAndSet(false, true)) release.accept(image); }
    }

    /** How many recent run times each model keeps for {@link #runStats}. */
    public static final int RECENT_RUNS = 64;

    private final Map<String, Slot> slots = new LinkedHashMap<>();
    private final Options opts;
    private final RunnerSelector selector;
    private final Clock clock;
    private final Consumer<Bitmap> release;
    private final Listener listener;
    private int usedMB; // guarded by this
    private volatile boolean shutdown;

    /**
     * @param release called exactly once per submitted image after its run (or rejection), e.g. {@code Bitmap::recycle}
     */
    public ModelScheduler(Map<String, ModelPackage> packages, RunnerSelector selector, Options opts, Clock clock,
                          Consumer<Bitmap> release, Listener listener) {
        this.opts = opts; this.selector = selector; this.clock = clock; this.release = release; this.listener = listener;
        for (ModelPackage p : packages.values()) slots.put(p.id(), new Slot(p));
    }

    /** Model ids in registry order. */
    public List<String> ids() { return new ArrayList<>(slots.keySet()); }

    public boolean has(String id) { return slots.containsKey(id); }

    public ModelPackage pkg(String id) { Slot s = slots.get(id); return s == null ? null : s.pkg; }

    /**
     * Queues one inference. The returned future fails with {@link SchedulerException} (load / budget problems) or the
     * runner's exception. {@code image} is handed to {@code release} when done, including when this method throws, when
     * the future is cancelled while it waits and when the scheduler shuts down.
     */
    public Future<Outcome> submit(String id, Bitmap image) throws SchedulerException { return submit(id, image, new Timings()); }

    /** As {@link #submit(String, Bitmap)}, recording queue wait, load and the runner's phases into {@code t}. */
    public Future<Outcome> submit(String id, Bitmap image, Timings t) throws SchedulerException {
        Slot s = slots.get(id);
        if (s == null) { release.accept(image); throw new SchedulerException(SchedulerException.Reason.UNKNOWN_MODEL, "unknown model: " + id); }
        if (shutdown) { release.accept(image); throw stopping(); }
        long t0 = clock.nowMs(), q0 = Timings.now();
        Task task = new Task(s, image, () -> runOn(s, image, t0, q0, t));
        try {
            s.worker.execute(task);
            return task;
        } catch (RejectedExecutionException e) {
            task.releaseImage();
            if (shutdown) throw stopping();
            throw new SchedulerException(SchedulerException.Reason.QUEUE_FULL, "model " + id + " is busy (queue of " + opts.queueSize + " full), retry shortly");
        }
    }

    private static SchedulerException stopping() { return new SchedulerException(SchedulerException.Reason.SHUTDOWN, "gateway is stopping"); }

    private Outcome runOn(Slot s, Bitmap image, long t0, long q0, Timings t) throws Exception {
        s.lock.lock();
        try {
            long m = t.since(Timings.QUEUE, q0);
            if (s.runner == null) { load(s); t.since(Timings.LOAD, m); }
            s.lastUsed = clock.nowMs();
            try {
                long r0 = System.nanoTime();
                RunResult r = s.runner.run(image, t);
                record(s, (System.nanoTime() - r0) / 1e6);
                s.runs++;
                return new Outcome(r, s.backend, clock.nowMs() - t0, t);
            } catch (Exception e) {
                s.failures++;
                throw e;
            } finally {
                s.lastUsed = clock.nowMs();
            }
        } finally {
            s.lock.unlock();
        }
    }

    /** Called on the slot's worker with its lock held. */
    private void load(Slot s) throws SchedulerException {
        reserve(s);
        s.state = ModelStatus.State.LOADING;
        try {
            RunnerSelector.Selection sel = selector.select(s.pkg);
            s.runner = sel.runner;
            s.backend = sel.runner.backend();
            s.error = null;
            s.skipped = sel.skipped;
            synchronized (s.recent) { s.recentN = 0; s.recentPos = 0; } // new backend: old samples no longer apply
            s.loads++;
            s.state = ModelStatus.State.LOADED;
            listener.event(s.pkg.id(), "loaded on " + s.backend + (sel.skipped.isEmpty() ? "" : " (skipped " + String.join("; ", sel.skipped) + ")"));
        } catch (Throwable t) {
            synchronized (this) { usedMB -= s.mem(); }
            s.state = ModelStatus.State.ERROR;
            s.error = t.getMessage();
            listener.event(s.pkg.id(), "load failed: " + t.getMessage());
            throw new SchedulerException(SchedulerException.Reason.LOAD_FAILED, "model " + s.pkg.id() + " failed to load: " + t.getMessage());
        }
    }

    /** Reserves budget for {@code s}, evicting idle least-recently-used models as needed. */
    private void reserve(Slot s) throws SchedulerException {
        int need = s.mem();
        if (need > opts.memoryBudgetMB)
            throw fail(s, SchedulerException.Reason.OVER_BUDGET, "model " + s.pkg.id() + " needs " + need + " MB, memory budget is " + opts.memoryBudgetMB + " MB");
        synchronized (this) {
            while (usedMB + need > opts.memoryBudgetMB) {
                Slot victim = null;
                for (Slot o : slots.values())
                    if (o != s && o.state == ModelStatus.State.LOADED && (victim == null || o.lastUsed < victim.lastUsed) && !o.lock.isLocked())
                        victim = o;
                if (victim == null)
                    throw fail(s, SchedulerException.Reason.OVER_BUDGET, "memory budget full (" + usedMB + "/" + opts.memoryBudgetMB
                            + " MB in use by busy models), retry shortly");
                unloadIfIdle(victim, "evicted for " + s.pkg.id() + " (memory budget)"); // if it just became busy, the next pass skips it
            }
            usedMB += need;
        }
    }

    private SchedulerException fail(Slot s, SchedulerException.Reason r, String msg) {
        s.error = msg;
        return new SchedulerException(r, msg);
    }

    /** Unloads {@code o} if nobody is using it. Returns true when unloaded. */
    private boolean unloadIfIdle(Slot o, String why) {
        if (!o.lock.tryLock()) return false;
        try {
            if (o.runner == null) return false;
            o.runner.unload();
            o.runner = null;
            o.state = ModelStatus.State.UNLOADED;
            synchronized (this) { usedMB -= o.mem(); }
            listener.event(o.pkg.id(), "unloaded: " + why);
            return true;
        } finally {
            o.lock.unlock();
        }
    }

    /** Unloads models idle for longer than {@code idleUnloadMs}. Call periodically. Returns the number unloaded. */
    public int reapIdle() {
        if (opts.idleUnloadMs <= 0) return 0;
        long now = clock.nowMs();
        int n = 0;
        for (Slot s : slots.values())
            if (s.state == ModelStatus.State.LOADED && s.worker.getQueue().isEmpty() && now - s.lastUsed >= opts.idleUnloadMs
                    && unloadIfIdle(s, "idle " + (now - s.lastUsed) / 1000 + " s")) n++;
        return n;
    }

    private static void record(Slot s, double ms) {
        synchronized (s.recent) {
            s.recent[s.recentPos] = ms;
            s.recentPos = (s.recentPos + 1) % RECENT_RUNS;
            if (s.recentN < RECENT_RUNS) s.recentN++;
        }
    }

    /** Recent run timings and load facts of one model (for node benchmarks), or null for an unknown id. */
    public RunStats runStats(String id) {
        Slot s = slots.get(id);
        if (s == null) return null;
        double[] samples;
        synchronized (s.recent) {
            samples = new double[s.recentN];
            for (int i = 0; i < s.recentN; i++) samples[i] = s.recent[(s.recentPos - s.recentN + i + RECENT_RUNS) % RECENT_RUNS];
        }
        return new RunStats(s.pkg.manifest.id, s.pkg.manifest.version, s.state, s.backend, s.error, s.loads, s.skipped, samples);
    }

    public synchronized int usedMB() { return usedMB; }

    public int budgetMB() { return opts.memoryBudgetMB; }

    /** Waiting requests each model accepts beyond the one running. */
    public int queueSize() { return opts.queueSize; }

    public List<ModelStatus> snapshot() {
        List<ModelStatus> out = new ArrayList<>();
        for (Slot s : slots.values())
            out.add(new ModelStatus(s.pkg.manifest, s.state, s.backend, s.error, s.worker.getQueue().size(), s.runs, s.failures));
        return Collections.unmodifiableList(out);
    }

    public ModelStatus status(String id) {
        for (ModelStatus m : snapshot()) if (m.manifest.id.equals(id)) return m;
        return null;
    }

    /** Stops accepting work, refuses what waits, waits briefly for running inferences and unloads everything. */
    public void shutdown() {
        shutdown = true;
        for (Slot s : slots.values())
            for (Runnable waiting : s.worker.shutdownNow()) ((Task) waiting).setException(stopping());
        for (Slot s : slots.values()) {
            try { s.worker.awaitTermination(5, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
            s.lock.lock();
            try {
                if (s.runner != null) { s.runner.unload(); s.runner = null; }
                s.state = ModelStatus.State.UNLOADED;
            } finally { s.lock.unlock(); }
        }
        synchronized (this) { usedMB = 0; }
    }
}
