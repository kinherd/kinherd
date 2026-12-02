// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Discovers installed model packages: every sub-directory {@code models/<id>/} holding a {@code manifest.json}.
 * A package that fails parsing, validation or verification is skipped and reported in {@link Scan#rejected}; one bad
 * package never prevents the others from being served.
 */
public final class ModelRegistry {
    public static final String MANIFEST = "manifest.json";
    private static final int MAX_MANIFEST_BYTES = 64 * 1024, MAX_LABELS = 100_000;

    private final PackageVerifier verifier;

    public ModelRegistry(PackageVerifier verifier) { this.verifier = verifier; }

    /** Result of one scan: accepted packages by id (sorted), and rejected directories with the reason. */
    public static final class Scan {
        public final Map<String, ModelPackage> accepted;
        public final Map<String, String> rejected;

        Scan(Map<String, ModelPackage> accepted, Map<String, String> rejected) {
            this.accepted = Collections.unmodifiableMap(accepted);
            this.rejected = Collections.unmodifiableMap(rejected);
        }

        /** This scan with the ids in {@code excluded} (id → reason) moved from accepted to rejected. */
        public Scan without(Map<String, String> excluded) {
            if (excluded == null || excluded.isEmpty()) return this;
            Map<String, ModelPackage> ok = new LinkedHashMap<>(accepted);
            Map<String, String> bad = new LinkedHashMap<>(rejected);
            for (Map.Entry<String, String> e : excluded.entrySet()) { ok.remove(e.getKey()); bad.put(e.getKey(), e.getValue()); }
            return new Scan(ok, bad);
        }
    }

    public Scan scan(File modelsDir) { return scan(new File[]{modelsDir}); }

    /**
     * Scans several model roots in order (app-internal storage first, then the adb-pushed external directory); a
     * package id found in an earlier root hides the same id in later ones.
     */
    public Scan scan(File... roots) {
        Map<String, ModelPackage> ok = new LinkedHashMap<>();
        Map<String, String> bad = new LinkedHashMap<>();
        for (File modelsDir : roots) {
            File[] dirs = modelsDir == null ? null : modelsDir.listFiles(File::isDirectory);
            if (dirs == null) continue;
            Arrays.sort(dirs);
            for (File d : dirs) {
                String id = d.getName();
                if (id.startsWith(".") || ok.containsKey(id) || bad.containsKey(id)) continue;
                try { ok.put(id, load(d)); }
                catch (ManifestException | PackageVerifier.VerificationException | IOException e) { bad.put(id, e.getMessage()); }
            }
        }
        return new Scan(sorted(ok), bad);
    }

    private static Map<String, ModelPackage> sorted(Map<String, ModelPackage> m) {
        Map<String, ModelPackage> out = new LinkedHashMap<>();
        new java.util.TreeMap<>(m).forEach(out::put);
        return out;
    }

    /** Loads and verifies one package directory. */
    public ModelPackage load(File dir) throws ManifestException, PackageVerifier.VerificationException, IOException {
        File mf = new File(dir, MANIFEST);
        if (!mf.isFile()) throw new ManifestException(MANIFEST + " missing");
        if (mf.length() > MAX_MANIFEST_BYTES) throw new ManifestException(MANIFEST + " larger than 64 KB");
        ModelManifest m = ModelManifest.parse(new String(Files.readAllBytes(mf.toPath()), StandardCharsets.UTF_8));
        if (!m.id.equals(dir.getName())) throw new ManifestException("id \"" + m.id + "\" must equal directory name \"" + dir.getName() + "\"");
        if (!new File(dir, m.file).isFile()) throw new ManifestException("model file missing: " + m.file);
        if (m.isChat() && m.llm.lora != null && !new File(dir, m.llm.lora).isFile()) throw new ManifestException("LoRA adapter file missing: " + m.llm.lora);
        if (m.isChat() && m.llm.mtp != null && !new File(dir, m.llm.mtp).isFile()) throw new ManifestException("MTP drafter file missing: " + m.llm.mtp);
        ModelPackage pkg = new ModelPackage(m, dir, m.output != null && m.output.kind == ModelManifest.Output.Kind.LABELS ? labels(dir, m.output.labels) : null);
        verifier.verify(pkg);
        return pkg;
    }

    private static List<String> labels(File dir, String name) throws ManifestException, IOException {
        File f = new File(dir, name);
        if (!f.isFile()) throw new ManifestException("labels file missing: " + name);
        List<String> out = new ArrayList<>();
        for (String line : Files.readAllLines(f.toPath(), StandardCharsets.UTF_8)) {
            String l = line.trim();
            if (!l.isEmpty()) out.add(l);
        }
        if (out.isEmpty()) throw new ManifestException("labels file is empty: " + name);
        if (out.size() > MAX_LABELS) throw new ManifestException("labels file has more than " + MAX_LABELS + " labels");
        return out;
    }
}
