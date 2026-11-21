// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

/**
 * The probe's micro-benchmarks (docs/DEVICE_PROBE.md, {@code bench}): per inference backend of this build flavor, the
 * generated reference CNN {@code aigw-ref-cnn-v1} (load + warm-up, then p50/p95 over the runs that fit its slot) and
 * the fp32 / int8 {@code FULLY_CONNECTED} matmuls; plus a memory-copy bandwidth. The models are byte-identical to the
 * Linux node's ({@code node-linux/internal/runtime/refmodel.go}, exported to {@code assets/refmodels}). Pure Java
 * around the {@link Backend} interface, so the timing and JSON are unit-tested with fake backends.
 */
public final class ProbeBench {

    public static final String REF_MODEL = "aigw-ref-cnn-v1";
    public static final String REF_FILE = REF_MODEL + ".tflite";
    public static final String FP32_FILE = "aigw-ref-matmul-fp32-v1.tflite";
    public static final String INT8_FILE = "aigw-ref-matmul-int8-v1.tflite";
    /** Operations of one matmul invoke: 2 × 64 × 1024 × 1024 (refmodel.go MatmulOps). */
    public static final double MATMUL_OPS = 2.0 * 64 * 1024 * 1024;
    /** Float input elements of the reference CNN and the fp32 matmul (the int8 matmul's input is left zeroed). */
    public static final int REF_INPUT = 224 * 224 * 3, FP32_INPUT = 64 * 1024;

    /** One loaded model on one backend. */
    public interface Session extends AutoCloseable {
        void invoke() throws Exception;
        @Override void close();
    }

    /** One inference backend; {@link #name()} equals the {@code backend} the node reports in benchmark frames. */
    public interface Backend {
        String name();
        String runtime();
        int threads();
        /** Loads {@code model}; {@code floatInputs} &gt; 0: the float input element count to zero-fill, 0 for an int8 input. */
        Session open(File model, int floatInputs) throws Exception;
    }

    /** Monotonic nanoseconds; replaced in tests. */
    public interface Clock { long nanos(); }

    private final Clock clock;
    /** Per-backend slots in ms: reference CNN, each matmul. */
    final long refSlotMs, mmSlotMs;
    private final int maxRefRuns;

    public ProbeBench(Clock clock, long refSlotMs, long mmSlotMs, int maxRefRuns) {
        this.clock = clock; this.refSlotMs = refSlotMs; this.mmSlotMs = mmSlotMs; this.maxRefRuns = maxRefRuns;
    }

    /** Defaults sized so ≤ 4 backends + memcopy stay within ~20 s. */
    public static ProbeBench standard() { return new ProbeBench(System::nanoTime, 2500, 700, 200); }

    /**
     * Benchmarks one backend. {@code skipped} collects partial failures (a matmul the backend cannot run); the entry
     * gets {@code error} only when neither the reference CNN nor the fp32 matmul ran, so the hub ignores it.
     */
    public JSONObject runtime(Backend b, File dir, List<String> skipped) throws JSONException {
        JSONObject r = new JSONObject().put("backend", b.name()).put("runtime", b.runtime());
        if (b.threads() > 0) r.put("threads", b.threads());
        String refErr = null, fpErr = null;
        try { ref(b, new File(dir, REF_FILE), r); } catch (Throwable t) { refErr = describe(t); }
        try { r.put("fp32MatmulGflops", round1(matmul(b, new File(dir, FP32_FILE), FP32_INPUT))); } catch (Throwable t) { fpErr = describe(t); }
        try { r.put("int8MatmulGops", round1(matmul(b, new File(dir, INT8_FILE), 0))); }
        catch (Throwable t) { skipped.add(b.name() + ": int8 matmul: " + describe(t)); }
        if (refErr != null && fpErr != null) r.put("error", refErr);
        else {
            if (refErr != null) skipped.add(b.name() + ": " + REF_MODEL + ": " + refErr);
            if (fpErr != null) skipped.add(b.name() + ": fp32 matmul: " + fpErr);
        }
        return r;
    }

    private void ref(Backend b, File f, JSONObject r) throws Exception {
        long t0 = clock.nanos();
        try (Session s = b.open(f, REF_INPUT)) {
            s.invoke();
            long t1 = clock.nanos();
            r.put("refModel", REF_MODEL).put("refModelLoadMs", round1((t1 - t0) / 1e6));
            long end = t1 + refSlotMs * 1_000_000L;
            List<Double> ms = new ArrayList<>();
            while (ms.size() < maxRefRuns) {
                long a = clock.nanos();
                if (a >= end && ms.size() >= 3) break;
                s.invoke();
                ms.add((clock.nanos() - a) / 1e6);
            }
            double[] v = new double[ms.size()];
            for (int i = 0; i < v.length; i++) v[i] = ms.get(i);
            r.put("refModelP50Ms", round1(percentile(v, 50))).put("refModelP95Ms", round1(percentile(v, 95))).put("refModelRuns", v.length);
        }
    }

    /** Throughput (10⁹ ops/s) of repeated invokes after one warm-up. */
    private double matmul(Backend b, File f, int floatInputs) throws Exception {
        try (Session s = b.open(f, floatInputs)) {
            s.invoke();
            long t0 = clock.nanos(), end = t0 + mmSlotMs * 1_000_000L, t;
            int n = 0;
            do { s.invoke(); n++; t = clock.nanos(); } while (t < end || n < 2);
            return MATMUL_OPS * n / ((t - t0) / 1e9) / 1e9;
        }
    }

    /** Nearest-rank percentile. */
    public static double percentile(double[] v, double p) {
        if (v.length == 0) return 0;
        double[] s = v.clone();
        Arrays.sort(s);
        int rank = (int) Math.ceil(p / 100.0 * s.length);
        return s[Math.max(0, Math.min(s.length - 1, rank - 1))];
    }

    static double round1(double x) { return Math.round(x * 10) / 10.0; }

    /** Exception class + message, first line, without file paths (the hub keeps only path tails anyway). */
    static String describe(Throwable t) {
        String m = t.getMessage();
        String s = t.getClass().getSimpleName() + (m == null ? "" : ": " + m.split("\n", 2)[0]);
        s = s.replaceAll("/[^\\s:]*/", "");
        return s.length() > 160 ? s.substring(0, 160) : s;
    }

    /**
     * Copy bandwidth in 10⁹ bytes/s (bytes read + written, STREAM "copy"), {@code threads} copying disjoint halves of
     * a {@code bytes}-sized buffer pair; best of a few rounds.
     */
    public static double memCopyGBps(int bytes, int threads, int rounds) throws InterruptedException {
        byte[] src = new byte[bytes], dst = new byte[bytes];
        for (int i = 0; i < bytes; i += 4096) src[i] = (byte) i;
        double best = 0;
        for (int r = 0; r < rounds; r++) {
            Thread[] ts = new Thread[threads];
            int chunk = bytes / threads;
            long t0 = System.nanoTime();
            for (int i = 0; i < threads; i++) {
                int off = i * chunk, len = i == threads - 1 ? bytes - off : chunk;
                ts[i] = new Thread(() -> System.arraycopy(src, off, dst, off, len));
                ts[i].start();
            }
            for (Thread t : ts) t.join();
            double s = (System.nanoTime() - t0) / 1e9;
            best = Math.max(best, 2.0 * bytes / s / 1e9);
        }
        return round1(best);
    }

    /** All backends, as the {@code bench} object (without the memcopy fields, which the caller adds). */
    public JSONObject run(List<Backend> backends, File dir, double budgetSec) throws JSONException {
        long t0 = clock.nanos();
        JSONArray rts = new JSONArray();
        List<String> skipped = new ArrayList<>();
        for (Backend b : backends) {
            if ((clock.nanos() - t0) / 1e9 > budgetSec) { skipped.add(b.name() + ": over the time budget"); continue; }
            rts.put(runtime(b, dir, skipped));
        }
        JSONObject o = new JSONObject().put("budgetSec", budgetSec).put("runtimes", rts);
        if (!skipped.isEmpty()) o.put("skipped", new JSONArray(skipped));
        o.put("elapsedSec", round1((clock.nanos() - t0) / 1e9));
        return o;
    }
}
