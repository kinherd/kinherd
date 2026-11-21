// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.util.List;

public class ModelManifestTest {
    static final String SHA = "a".repeat(64);

    static JSONObject clip() throws Exception {
        return new JSONObject(LegacyMigration.clipManifest(SHA));
    }

    static JSONObject classifier() throws Exception {
        return new JSONObject().put("schema", 1).put("id", "mobilenet-v2").put("version", "2.1").put("task", "image-classification")
                .put("file", "model.tflite").put("sha256", SHA).put("runtime", "litert")
                .put("accelerators", new JSONArray().put("npu").put("cpu"))
                .put("input", new JSONObject().put("kind", "image").put("size", 224).put("preprocess", "center-crop")
                        .put("layout", "NHWC").put("dtype", "uint8"))
                .put("output", new JSONObject().put("kind", "labels").put("labels", "labels.txt").put("topK", 3).put("softmax", true))
                .put("memoryMB", 40);
    }

    static List<String> problems(JSONObject o) {
        try { ModelManifest.parse(o.toString()); fail("expected ManifestException"); return null; }
        catch (ManifestException e) { return e.problems(); }
    }

    @Test public void parsesLegacyClipManifest() throws Exception {
        ModelManifest m = ModelManifest.parse(clip().toString());
        assertEquals("clip-l14-336", m.id);
        assertEquals("1", m.version);
        assertEquals(ModelManifest.Task.IMAGE_EMBEDDING, m.task);
        assertEquals(List.of(ModelManifest.Accelerator.GPU, ModelManifest.Accelerator.CPU), m.accelerators);
        assertEquals(336, m.input.size);
        assertEquals(ModelManifest.Preprocess.CLIP_TWO_VIEW, m.input.preprocess);
        assertEquals(ModelManifest.Layout.NCHW, m.input.layout);
        assertEquals(0.26862954f, m.input.std()[0], 1e-7);
        assertEquals(768, m.output.dim);
        assertTrue(m.output.normalize);
        assertEquals(700, m.memoryMB);
        assertEquals("embedding 768", m.outputSummary());
    }

    @Test public void parsesUint8Classifier() throws Exception {
        ModelManifest m = ModelManifest.parse(classifier().toString());
        assertEquals(ModelManifest.DType.UINT8, m.input.dtype);
        assertEquals(ModelManifest.Output.Kind.LABELS, m.output.kind);
        assertEquals("labels.txt", m.output.labels);
        assertEquals(3, m.output.topK);
        assertTrue(m.output.softmax);
        assertEquals("mobilenet-v2", m.name); // defaults to id
    }

    @Test public void rejectsInvalidJson() {
        try { ModelManifest.parse("{nope"); fail(); }
        catch (ManifestException e) { assertTrue(e.getMessage().startsWith("not valid JSON")); }
    }

    @Test public void collectsAllProblems() throws Exception {
        JSONObject o = clip().put("schema", 2).put("id", "Bad Id").put("runtime", "onnx").put("memoryMB", 0);
        List<String> p = problems(o);
        assertEquals(4, p.size());
        assertTrue(p.get(0).startsWith("schema"));
    }

    @Test public void rejectsUnknownFieldAndPathTraversal() throws Exception {
        List<String> p = problems(clip().put("flie", "x").put("file", "../evil.tflite"));
        assertTrue(p.contains("flie: unknown field"));
        assertTrue(p.stream().anyMatch(s -> s.startsWith("file: must be a plain file name")));
    }

    @Test public void rejectsBadAccelerators() throws Exception {
        assertTrue(problems(clip().put("accelerators", new JSONArray())).get(0).startsWith("accelerators: non-empty"));
        assertTrue(problems(clip().put("accelerators", new JSONArray().put("gpu").put("gpu"))).get(0).contains("duplicate gpu"));
        assertTrue(problems(clip().put("accelerators", new JSONArray().put("tpu"))).get(0).contains("must be gpu, npu or cpu"));
    }

    @Test public void floatInputNeedsMeanAndStd() throws Exception {
        JSONObject o = clip();
        o.getJSONObject("input").remove("mean");
        o.getJSONObject("input").put("std", new JSONArray().put(1).put(0).put(1));
        List<String> p = problems(o);
        assertTrue(p.contains("input.mean: 3 numbers required for float32"));
        assertTrue(p.contains("input.std: values must be > 0"));
    }

    @Test public void taskMustMatchOutput() throws Exception {
        List<String> p = problems(clip().put("task", "image-classification"));
        assertTrue(p.get(0).startsWith("output.kind: task image-classification needs labels"));
    }

    @Test public void signatureNeedsBothFields() throws Exception {
        assertTrue(problems(clip().put("sig", "abc")).contains("publicKeyId/sig: give both or neither"));
        ModelManifest m = ModelManifest.parse(clip().put("sig", "abc").put("publicKeyId", "maker-1").toString());
        assertEquals("maker-1", m.publicKeyId);
    }

    @Test public void rejectsBadSha() throws Exception {
        assertTrue(problems(clip().put("sha256", "ABC")).contains("sha256: must be 64 lowercase hex chars"));
        assertTrue(problems(clipWithout("sha256")).contains("sha256: required"));
    }

    private static JSONObject clipWithout(String key) throws Exception { JSONObject o = clip(); o.remove(key); return o; }

    @Test public void optionalNnapiAccelerator() throws Exception {
        assertNull(ModelManifest.parse(classifier().toString()).nnapiAccelerator);
        assertEquals("mtk-mdla_shim", ModelManifest.parse(classifier().put("nnapiAccelerator", "mtk-mdla_shim").toString()).nnapiAccelerator);
        assertTrue(problems(classifier().put("nnapiAccelerator", "bad name")).get(0).startsWith("nnapiAccelerator: must match"));
    }

    /** {@code compute} is the hub's estimator metadata (docs/MODEL_PACKAGE.md): accepted, must be an object. */
    @Test public void optionalCompute() throws Exception {
        JSONObject c = new JSONObject().put("gflopsPerInvoke", 5.1).put("invokesPerRequest", 1).put("weightDtype", "int8");
        assertEquals("mobilenet-v2", ModelManifest.parse(classifier().put("compute", c).toString()).id);
        assertTrue(problems(classifier().put("compute", "fast")).contains("compute: must be an object"));
    }
}
