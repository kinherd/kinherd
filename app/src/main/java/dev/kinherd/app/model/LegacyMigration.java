// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;

/**
 * One-time migration from the MVP layout ({@code models/clip_l14_336.tflite}) to a package
 * ({@code models/clip-l14-336/manifest.json + clip_l14_336.tflite}). The SHA-256 is computed once here and stored in
 * the manifest, after which {@link Sha256Verifier} caches the check.
 */
public final class LegacyMigration {
    public static final String LEGACY_FILE = "clip_l14_336.tflite", CLIP_ID = "clip-l14-336";
    static final double[] CLIP_MEAN = {0.48145466, 0.4578275, 0.40821073};
    static final double[] CLIP_STD = {0.26862954, 0.26130258, 0.27577711};

    private LegacyMigration() {}

    /**
     * Migrates if the legacy file exists. Returns a one-line description of what happened, or null when there was
     * nothing to do. Never overwrites an existing package.
     */
    public static String migrate(File modelsDir) throws IOException {
        File legacy = new File(modelsDir, LEGACY_FILE);
        File dir = new File(modelsDir, CLIP_ID);
        File target = new File(dir, LEGACY_FILE);
        boolean hasManifest = new File(dir, ModelRegistry.MANIFEST).exists();
        if (legacy.isFile()) {
            if (hasManifest)
                return "legacy " + LEGACY_FILE + " left in place: package " + CLIP_ID + " already exists (delete one of them)";
            if (!dir.isDirectory() && !dir.mkdirs()) throw new IOException("cannot create " + dir);
            Files.move(legacy.toPath(), target.toPath(), StandardCopyOption.ATOMIC_MOVE);
        } else if (hasManifest || !target.isFile()) {
            return null; // nothing to migrate (or an earlier migration was interrupted after the move: finish it below)
        }
        String sha = Hashing.sha256Hex(target);
        File tmp = new File(dir, ModelRegistry.MANIFEST + ".tmp");
        Files.write(tmp.toPath(), clipManifest(sha).getBytes(StandardCharsets.UTF_8));
        Files.move(tmp.toPath(), new File(dir, ModelRegistry.MANIFEST).toPath(), StandardCopyOption.ATOMIC_MOVE);
        return "migrated legacy " + LEGACY_FILE + " to package " + CLIP_ID;
    }

    /** Manifest for the MVP's CLIP ViT-L/14-336 image encoder (fp16 weights, float32 I/O). */
    static String clipManifest(String sha256) {
        try {
            JSONObject in = new JSONObject().put("kind", "image").put("size", 336).put("preprocess", "clip-two-view")
                    .put("layout", "NCHW").put("dtype", "float32").put("mean", new JSONArray(CLIP_MEAN)).put("std", new JSONArray(CLIP_STD));
            JSONObject out = new JSONObject().put("kind", "embedding").put("dim", 768).put("normalize", true);
            return new JSONObject().put("schema", ModelManifest.SCHEMA).put("id", CLIP_ID).put("version", "1")
                    .put("name", "CLIP ViT-L/14-336 image encoder").put("task", "image-embedding").put("file", LEGACY_FILE)
                    .put("sha256", sha256).put("runtime", "litert").put("accelerators", new JSONArray().put("gpu").put("cpu"))
                    .put("input", in).put("output", out).put("memoryMB", 700).toString(2);
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }
}
