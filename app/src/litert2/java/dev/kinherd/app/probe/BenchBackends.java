// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import android.content.Context;

import com.google.ai.edge.litert.Accelerator;
import com.google.ai.edge.litert.CompiledModel;
import com.google.ai.edge.litert.Environment;
import com.google.ai.edge.litert.TensorBuffer;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.util.ArrayList;
import java.util.List;

/**
 * The litert2 flavor's probe backends, named as its runners report them: {@code litert-gpu}, {@code litert-npu},
 * {@code litert-cpu} (LiteRT 2 CompiledModel) and {@code interpreter-xnnpack} (the classic Interpreter that runs
 * uint8 packages).
 */
public final class BenchBackends {
    private BenchBackends() {}

    static final String RUNTIME = "litert 2.3.2";

    /** No device discovery in this flavor (its accelerators are fixed). */
    public static void discoverIfNeeded(File model) {}

    public static List<ProbeBench.Backend> list(Context ctx, int threads) {
        List<ProbeBench.Backend> out = new ArrayList<>();
        out.add(new Compiled(ctx, Accelerator.GPU));
        out.add(new Compiled(ctx, Accelerator.NPU));
        out.add(new Compiled(ctx, Accelerator.CPU));
        out.add(new InterpreterBackend("interpreter-xnnpack", RUNTIME, threads));
        return out;
    }

    /** {@code compute.tflite.devices} (and {@code compute.nnapi}, which this flavor cannot use) from the bench results. */
    public static void compute(JSONObject compute, JSONArray runtimes) throws JSONException {
        JSONArray devs = new JSONArray().put(new JSONObject().put("name", "CPU (XNNPACK)").put("type", "cpu"));
        for (int i = 0; runtimes != null && i < runtimes.length(); i++) {
            JSONObject r = runtimes.getJSONObject(i);
            if (r.has("error")) continue;
            if ("litert-gpu".equals(r.optString("backend"))) devs.put(new JSONObject().put("name", "GPU (LiteRT)").put("type", "gpu"));
            if ("litert-npu".equals(r.optString("backend"))) devs.put(new JSONObject().put("name", "NPU (LiteRT)").put("type", "npu"));
        }
        compute.put("tflite", new JSONObject().put("usable", true).put("present", true).put("version", "2.3.2")
                .put("via", "litert CompiledModel + Interpreter").put("devices", devs));
        compute.put("nnapi", new JSONObject().put("usable", false).put("present", android.os.Build.VERSION.SDK_INT >= 27)
                .put("notes", "the litert2 build has no NNAPI delegate"));
    }

    private static final class Compiled implements ProbeBench.Backend {
        private final Context ctx;
        private final Accelerator acc;
        Compiled(Context ctx, Accelerator acc) { this.ctx = ctx; this.acc = acc; }

        @Override public String name() { return "litert-" + acc.name().toLowerCase(java.util.Locale.ROOT); }
        @Override public String runtime() { return RUNTIME; }
        @Override public int threads() { return 0; }

        @Override public ProbeBench.Session open(File model, int floatInputs) throws Exception {
            Environment env = Environment.create(ctx);
            CompiledModel cm = null;
            List<TensorBuffer> ins = null, outs = null;
            try {
                cm = CompiledModel.Companion.create(model.getAbsolutePath(), new CompiledModel.Options(acc), env);
                ins = cm.createInputBuffers(0);
                outs = cm.createOutputBuffers(0);
                if (floatInputs > 0) ins.get(0).writeFloat(new float[floatInputs]);
            } catch (Throwable t) {
                close(env, cm, ins, outs);
                throw t;
            }
            final CompiledModel m = cm;
            final List<TensorBuffer> i = ins, o = outs;
            return new ProbeBench.Session() {
                @Override public void invoke() throws Exception {
                    m.run(i, o, 0);
                    if (floatInputs > 0) o.get(0).readFloat(); // GPU runs are asynchronous: wait for the result
                }
                @Override public void close() { Compiled.close(env, m, i, o); }
            };
        }

        static void close(Environment env, CompiledModel cm, List<TensorBuffer> ins, List<TensorBuffer> outs) {
            for (List<TensorBuffer> l : java.util.Arrays.asList(ins, outs)) if (l != null) for (TensorBuffer b : l) quiet(b);
            quiet(cm);
            quiet(env);
        }

        private static void quiet(AutoCloseable c) { if (c != null) try { c.close(); } catch (Throwable ignored) {} }
    }
}
