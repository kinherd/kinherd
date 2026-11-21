// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelManifest.Accelerator;
import dev.kinherd.app.model.ModelPackage;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.File;
import java.util.List;

public class NnapiFactoryTest {

    static ModelPackage pkg(String nnapiAccelerator) throws Exception {
        JSONObject o = new JSONObject().put("schema", 1).put("id", "m").put("version", "1").put("task", "image-classification")
                .put("file", "m.tflite").put("sha256", "0".repeat(64)).put("runtime", "litert")
                .put("accelerators", new JSONArray().put("npu").put("cpu"))
                .put("input", new JSONObject().put("kind", "image").put("size", 8).put("preprocess", "resize")
                        .put("layout", "NHWC").put("dtype", "uint8"))
                .put("output", new JSONObject().put("kind", "labels").put("labels", "l.txt"))
                .put("memoryMB", 10);
        if (nnapiAccelerator != null) o.put("nnapiAccelerator", nnapiAccelerator);
        return new ModelPackage(ModelManifest.parse(o.toString()), new File("/x"), List.of("a"));
    }

    @Test public void mapsAcceleratorsForBothDtypes() throws Exception {
        LiteRtRunnerFactory f = new LiteRtRunnerFactory(null, 2);
        ModelPackage p = pkg("mtk-mdla_shim");
        assertTrue(f.create(p, Accelerator.NPU) instanceof InterpreterRunner);
        assertTrue(f.create(p, Accelerator.CPU) instanceof InterpreterRunner);
        assertNull(f.create(p, Accelerator.GPU));
        assertTrue(f.create(RunnerSelectorTest.pkg("cpu"), Accelerator.NPU) instanceof InterpreterRunner);
    }

    @Test public void hookLabelNamesTheAccelerator() throws Exception {
        assertEquals("nnapi:mtk-mdla_shim", new NnApiHook().label(pkg("mtk-mdla_shim")));
        assertEquals("nnapi", new NnApiHook().label(pkg(null)));
    }
}
