// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

public class ModelRegistryTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    private static void write(File f, String s) throws Exception { Files.write(f.toPath(), s.getBytes(StandardCharsets.UTF_8)); }

    private File pkg(File models, String id, byte[] model, JSONObject manifest) throws Exception {
        File d = new File(models, id);
        d.mkdirs();
        Files.write(new File(d, manifest.getString("file")).toPath(), model);
        write(new File(d, "manifest.json"), manifest.toString());
        return d;
    }

    private static ModelRegistry registry() {
        return new ModelRegistry(PackageVerifier.all(new Sha256Verifier(), new SignatureVerifier(false)));
    }

    @Test public void acceptsValidAndReportsInvalidPackages() throws Exception {
        File models = tmp.newFolder("models");
        byte[] bytes = "fake model".getBytes(StandardCharsets.UTF_8);
        JSONObject good = ModelManifestTest.clip().put("id", "good").put("file", "m.tflite").put("sha256", Hashing.sha256Hex(bytes));
        pkg(models, "good", bytes, good);
        pkg(models, "tampered", bytes, ModelManifestTest.clip().put("id", "tampered").put("file", "m.tflite"));
        pkg(models, "wrongdir", bytes, ModelManifestTest.clip().put("id", "other").put("file", "m.tflite"));
        new File(models, "empty").mkdirs();
        JSONObject cls = ModelManifestTest.classifier().put("id", "cls").put("sha256", Hashing.sha256Hex(bytes));
        File c = pkg(models, "cls", bytes, cls);
        write(new File(c, "labels.txt"), "cat\n\ndog\n");

        ModelRegistry.Scan s = registry().scan(models);
        assertEquals(java.util.List.of("cls", "good"), new java.util.ArrayList<>(s.accepted.keySet()));
        assertEquals(java.util.List.of("cat", "dog"), s.accepted.get("cls").labels());
        assertTrue(s.rejected.get("tampered").startsWith("sha256 mismatch"));
        assertTrue(s.rejected.get("wrongdir").contains("must equal directory name"));
        assertEquals("manifest.json missing", s.rejected.get("empty"));
        assertTrue(new File(models, "good/.verified").isFile());
    }

    @Test public void missingLabelsFileIsRejected() throws Exception {
        File models = tmp.newFolder("models");
        byte[] bytes = {1, 2, 3};
        pkg(models, "cls", bytes, ModelManifestTest.classifier().put("id", "cls").put("sha256", Hashing.sha256Hex(bytes)));
        assertEquals("labels file missing: labels.txt", registry().scan(models).rejected.get("cls"));
    }

    @Test public void requiredSignatureRejectsUntilImplemented() throws Exception {
        File models = tmp.newFolder("models");
        byte[] bytes = {1};
        pkg(models, "good", bytes, ModelManifestTest.clip().put("id", "good").put("file", "m.tflite").put("sha256", Hashing.sha256Hex(bytes)));
        ModelRegistry strict = new ModelRegistry(PackageVerifier.all(new Sha256Verifier(), new SignatureVerifier(true)));
        assertEquals("unsigned package (signatures required)", strict.scan(models).rejected.get("good"));
    }

    @Test public void missingDirectoryGivesEmptyScan() {
        ModelRegistry.Scan s = registry().scan(new File(tmp.getRoot(), "nope"));
        assertTrue(s.accepted.isEmpty());
        assertTrue(s.rejected.isEmpty());
    }

    @Test public void migratesLegacyClipFile() throws Exception {
        File models = tmp.newFolder("models");
        byte[] bytes = "clip weights".getBytes(StandardCharsets.UTF_8);
        Files.write(new File(models, LegacyMigration.LEGACY_FILE).toPath(), bytes);
        assertNotNull(LegacyMigration.migrate(models));
        assertFalse(new File(models, LegacyMigration.LEGACY_FILE).exists());
        ModelPackage p = registry().scan(models).accepted.get("clip-l14-336");
        assertNotNull(p);
        assertEquals(Hashing.sha256Hex(bytes), p.manifest.sha256);
        assertNull(LegacyMigration.migrate(models)); // idempotent
    }

    @Test public void finishesInterruptedMigration() throws Exception {
        File models = tmp.newFolder("models");
        File d = new File(models, LegacyMigration.CLIP_ID);
        d.mkdirs();
        Files.write(new File(d, LegacyMigration.LEGACY_FILE).toPath(), new byte[]{9});
        assertNotNull(LegacyMigration.migrate(models));
        assertTrue(registry().scan(models).accepted.containsKey("clip-l14-336"));
    }

    @Test public void neverOverwritesExistingPackage() throws Exception {
        File models = tmp.newFolder("models");
        assertNull(LegacyMigration.migrate(models));
        File d = new File(models, LegacyMigration.CLIP_ID);
        d.mkdirs();
        write(new File(d, "manifest.json"), "{}");
        Files.write(new File(models, LegacyMigration.LEGACY_FILE).toPath(), new byte[]{1});
        assertTrue(LegacyMigration.migrate(models).contains("left in place"));
        assertTrue(new File(models, LegacyMigration.LEGACY_FILE).exists());
    }
}
