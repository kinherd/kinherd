// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import java.util.Collections;
import java.util.List;

/** Output of one model run: either an embedding vector or a ranked label list (exactly one is non-null). */
public final class RunResult {
    /** One classifier label with its score (probability when softmax is on, else the dequantised logit). */
    public static final class Label {
        public final String label;
        public final float score;

        public Label(String label, float score) { this.label = label; this.score = score; }
    }

    private final float[] embedding;
    private final List<Label> labels;

    private RunResult(float[] embedding, List<Label> labels) { this.embedding = embedding; this.labels = labels; }

    public static RunResult embedding(float[] v) { return new RunResult(v.clone(), null); }

    public static RunResult labels(List<Label> l) { return new RunResult(null, Collections.unmodifiableList(l)); }

    public boolean isEmbedding() { return embedding != null; }

    public float[] embedding() { return embedding == null ? null : embedding.clone(); }

    public List<Label> labels() { return labels; }
}
