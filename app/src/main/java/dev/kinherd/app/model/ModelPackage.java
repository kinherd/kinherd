// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import java.io.File;
import java.util.Collections;
import java.util.List;

/**
 * An installed, validated model package: its manifest, the model file, (for classifiers) the loaded label list, and
 * the node's per-device {@link ModelTweaks} from an applied recipe.
 */
public final class ModelPackage {
    public final ModelManifest manifest;
    public final File dir, modelFile;
    public final ModelTweaks tweaks;
    private final List<String> labels;

    public ModelPackage(ModelManifest manifest, File dir, List<String> labels) { this(manifest, dir, labels, ModelTweaks.NONE); }

    public ModelPackage(ModelManifest manifest, File dir, List<String> labels, ModelTweaks tweaks) {
        this.manifest = manifest;
        this.dir = dir;
        this.modelFile = new File(dir, manifest.file);
        this.labels = labels == null ? Collections.emptyList() : Collections.unmodifiableList(labels);
        this.tweaks = tweaks == null ? ModelTweaks.NONE : tweaks;
    }

    /** With a recipe's tweaks; its thread count is capped at this device's cores. */
    public ModelPackage withTweaks(ModelTweaks t) { return new ModelPackage(manifest, dir, labels, t.within(Runtime.getRuntime().availableProcessors())); }

    public String id() { return manifest.id; }

    /** Class labels in output order; empty for embedding models. */
    public List<String> labels() { return labels; }

    /** Accelerator preference: the recipe's tweak if set, else the manifest's. */
    public List<ModelManifest.Accelerator> accelerators() { return tweaks.accelerators != null ? tweaks.accelerators : manifest.accelerators; }

    /** NNAPI device for "npu" (nnapi flavor): the recipe's tweak if set, else the manifest's; null = NNAPI chooses. */
    public String nnapiAccelerator() { return tweaks.nnapiAccelerator != null ? tweaks.nnapiAccelerator : manifest.nnapiAccelerator; }
}
