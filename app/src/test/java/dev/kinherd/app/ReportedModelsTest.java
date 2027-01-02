// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;

import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.model.Hashing;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.model.ModelRegistry;
import dev.kinherd.app.model.PackageVerifier;
import dev.kinherd.app.model.Sha256Verifier;
import dev.kinherd.app.model.SignatureVerifier;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.Clock;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.Map;

/** What hello and heartbeat say about the packages on the disk: a signed one with its manifest's SHA-256. */
public class ReportedModelsTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    /** An unsigned picture package's manifest. */
    public static JSONObject manifest(String id, String sha256) throws Exception {
        return new JSONObject().put("schema", 1).put("id", id).put("version", "1").put("task", "image-embedding").put("file", "m.tflite")
                .put("sha256", sha256).put("runtime", "litert").put("accelerators", new JSONArray().put("cpu")).put("memoryMB", 40)
                .put("input", new JSONObject().put("kind", "image").put("size", 224).put("preprocess", "center-crop").put("layout", "NHWC").put("dtype", "uint8"))
                .put("output", new JSONObject().put("kind", "embedding").put("dim", 768));
    }

    private File pkg(String id, boolean signed) throws Exception {
        byte[] model = ("model " + id).getBytes(StandardCharsets.UTF_8);
        String manifest = manifest(id, Hashing.sha256Hex(model)).toString();
        File d = new File(tmp.getRoot(), id);
        Files.createDirectory(d.toPath());
        Files.write(new File(d, "m.tflite").toPath(), model);
        Files.write(new File(d, "manifest.json").toPath(), (signed ? TestKeys.sign(manifest) : manifest).getBytes(StandardCharsets.UTF_8));
        return d;
    }

    @Test public void signedUnsignedAndChat() throws Exception {
        File manifest = new File(pkg("signed", true), "manifest.json");
        pkg("unsigned", false);
        String sum = Hashing.sha256Hex(Files.readAllBytes(manifest.toPath()));
        Map<String, ModelPackage> pkgs = new ModelRegistry(PackageVerifier.all(new Sha256Verifier(), new SignatureVerifier(false, TestKeys.trusted())))
                .scan(tmp.getRoot()).accepted;
        Map<String, String> sums = GatewayCore.manifestSums(pkgs);
        ModelScheduler sched = new ModelScheduler(pkgs, new RunnerSelector((p, acc) -> null), new ModelScheduler.Options(1, 0, 1000), Clock.SYSTEM,
                b -> {}, (id, msg) -> {});
        JSONObject chat = new JSONObject().put("id", "chatty").put("version", "1").put("task", "chat");
        String chatBefore = chat.toString();

        JSONArray a = GatewayCore.reportedModels(sched, new Chat(new JSONArray().put(chat)), sums);
        assertEquals(3, a.length());
        assertEquals("signed", a.getJSONObject(0).getString("id"));
        assertEquals(sum, a.getJSONObject(0).getString("manifestSha256"));
        assertEquals("unsigned", a.getJSONObject(1).getString("id"));
        assertFalse(a.getJSONObject(1).has("manifestSha256"));
        assertEquals("the chat runtime's own entry", chatBefore, a.getJSONObject(2).toString());

        Files.delete(manifest.toPath()); // a heartbeat does not read the disk
        assertEquals(sum, GatewayCore.reportedModels(sched, null, sums).getJSONObject(0).getString("manifestSha256"));
        sched.shutdown();
    }

    private static final class Chat implements ChatModels {
        private final JSONArray models;
        Chat(JSONArray models) { this.models = models; }
        @Override public boolean has(String id) { return false; }
        @Override public String version(String id) { return null; }
        @Override public JSONArray models() { return models; }
        @Override public String manifestSha256(String id) { return null; }
        @Override public Result run(String id, byte[] body) { throw new AssertionError("no job"); }
        @Override public Result runOther(String id, byte[] body, Job job) { throw new AssertionError("no job"); }
        @Override public String endpointProblem() { return null; }
        @Override public void close() {}
    }
}
