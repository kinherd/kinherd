// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.graphics.Bitmap;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelManifest.Accelerator;
import dev.kinherd.app.model.ModelPackage;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.File;
import java.util.ArrayList;
import java.util.List;

public class RunnerSelectorTest {

    static ModelPackage pkg(String... accs) throws Exception {
        JSONArray a = new JSONArray();
        for (String s : accs) a.put(s);
        JSONObject o = new JSONObject().put("schema", 1).put("id", "m").put("version", "1").put("task", "image-classification")
                .put("file", "m.tflite").put("sha256", "0".repeat(64)).put("runtime", "litert").put("accelerators", a)
                .put("input", new JSONObject().put("kind", "image").put("size", 8).put("preprocess", "resize")
                        .put("layout", "NHWC").put("dtype", "uint8"))
                .put("output", new JSONObject().put("kind", "labels").put("labels", "l.txt").put("topK", 2).put("softmax", true))
                .put("memoryMB", 10);
        return new ModelPackage(ModelManifest.parse(o.toString()), new File("/nonexistent"), List.of("cat", "dog", "fox"));
    }

    static final class Fake implements ModelRunner {
        final boolean fails; int unloads;
        Fake(boolean fails) { this.fails = fails; }
        @Override public void load() { if (fails) throw new IllegalStateException("boom"); }
        @Override public RunResult run(Bitmap b) { return RunResult.embedding(new float[]{1}); }
        @Override public void unload() { unloads++; }
        @Override public String backend() { return "fake"; }
    }

    @Test public void picksFirstThatLoadsAndRecordsSkips() throws Exception {
        List<Fake> made = new ArrayList<>();
        RunnerSelector s = new RunnerSelector((p, acc) -> {
            if (acc == Accelerator.GPU) return null;
            Fake f = new Fake(acc == Accelerator.NPU);
            made.add(f);
            return f;
        });
        RunnerSelector.Selection sel = s.select(pkg("gpu", "npu", "cpu"));
        assertEquals(Accelerator.CPU, sel.accelerator);
        assertSame(made.get(1), sel.runner);
        assertEquals(1, made.get(0).unloads); // failed runner was cleaned up
        assertEquals(2, sel.skipped.size());
        assertTrue(sel.skipped.get(0).startsWith("gpu: not supported for uint8"));
        assertTrue(sel.skipped.get(1).contains("boom"));
    }

    @Test public void failsWithAllReasons() throws Exception {
        try { new RunnerSelector((p, a) -> new Fake(true)).select(pkg("npu", "cpu")); fail(); }
        catch (Exception e) {
            assertTrue(e.getMessage().contains("npu: IllegalStateException boom"));
            assertTrue(e.getMessage().contains("cpu: IllegalStateException boom"));
        }
    }

    @Test public void decoderAppliesSoftmaxAndTopK() throws Exception {
        RunResult r = new OutputDecoder(pkg("cpu")).decode(List.of(new float[]{0f, 2f, 1f}));
        assertEquals(2, r.labels().size());
        assertEquals("dog", r.labels().get(0).label);
        assertEquals("fox", r.labels().get(1).label);
        float total = 0;
        for (float x : PostProcess.softmax(new float[]{0f, 2f, 1f})) total += x;
        assertEquals(1f, total, 1e-6);
    }
}
