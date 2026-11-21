// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import android.content.Context;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;
import org.tensorflow.lite.Interpreter;
import org.tensorflow.lite.nnapi.NnApiDelegate;

import java.io.File;
import java.util.ArrayList;
import java.util.List;

/**
 * The nnapi flavor's probe backends, named as its runners report them: {@code interpreter-xnnpack}, {@code nnapi}
 * (NNAPI choosing the device) and {@code nnapi:<accelerator>} for each NNAPI device found. Java has no NNAPI device
 * list, so known vendor device names are tried: one counts when the reference CNN compiles on it with NNAPI's CPU
 * fallback disabled ({@link #discoverIfNeeded}).
 */
public final class BenchBackends {
    private BenchBackends() {}

    static final String RUNTIME = "litert 1.4.2";
    /** NNAPI device names tried (MediaTek, Qualcomm, Google, Samsung, Arm NN). */
    static final String[] CANDIDATES = {"mtk-mdla_shim", "mtk-neuron_shim", "mtk-gpu_shim", "mtk-dsp_shim", "qti-dsp", "qti-gpu", "qti-hta",
            "google-edgetpu", "eden-drv", "armnn"};
    private static final List<String> found = new ArrayList<>();

    public static List<ProbeBench.Backend> list(Context ctx, int threads) {
        List<ProbeBench.Backend> out = new ArrayList<>();
        out.add(new InterpreterBackend("interpreter-xnnpack", RUNTIME, threads));
        out.add(new Nnapi(null, threads));
        for (String a : found) out.add(new Nnapi(a, threads));
        return out;
    }

    /** Finds the NNAPI devices among {@link #CANDIDATES} that compile {@code model}; call before {@link #list}. */
    public static void discoverIfNeeded(File model) {
        found.clear();
        if (android.os.Build.VERSION.SDK_INT < 29) return; // accelerator names need NNAPI 1.2
        for (String a : CANDIDATES) {
            try (ProbeBench.Session s = new Nnapi(a, 1).open(model, 0)) { found.add(a); }
            catch (Throwable ignored) { /* not on this device */ }
        }
    }

    public static void compute(JSONObject compute, JSONArray runtimes) throws JSONException {
        JSONArray tf = new JSONArray().put(new JSONObject().put("name", "CPU (XNNPACK)").put("type", "cpu"));
        JSONArray nn = new JSONArray();
        for (String a : found) nn.put(new JSONObject().put("name", a).put("type", a.contains("gpu") ? "gpu" : "npu"));
        boolean nnOk = false;
        for (int i = 0; runtimes != null && i < runtimes.length(); i++) {
            JSONObject r = runtimes.getJSONObject(i);
            if (r.optString("backend").startsWith("nnapi") && !r.has("error")) nnOk = true;
        }
        if (nnOk) tf.put(new JSONObject().put("name", "NNAPI delegate").put("type", "npu"));
        compute.put("tflite", new JSONObject().put("usable", true).put("present", true).put("version", "1.4.2")
                .put("via", "litert Interpreter").put("devices", tf));
        JSONObject n = new JSONObject().put("usable", nnOk || !found.isEmpty()).put("present", true)
                .put("version", "API " + android.os.Build.VERSION.SDK_INT).put("via", "NnApiDelegate");
        if (nn.length() > 0) n.put("devices", nn);
        compute.put("nnapi", n);
    }

    private static final class Nnapi extends InterpreterBackend {
        private final String acc;
        Nnapi(String acc, int threads) { super(acc == null ? "nnapi" : "nnapi:" + acc, RUNTIME, threads); this.acc = acc; }

        @Override protected AutoCloseable attach(Interpreter.Options o) {
            NnApiDelegate.Options no = new NnApiDelegate.Options().setAllowFp16(true)
                    .setExecutionPreference(NnApiDelegate.Options.EXECUTION_PREFERENCE_SUSTAINED_SPEED);
            if (acc != null) no.setAcceleratorName(acc).setUseNnapiCpu(false);
            NnApiDelegate d = new NnApiDelegate(no);
            o.addDelegate(d);
            return d;
        }
    }
}
