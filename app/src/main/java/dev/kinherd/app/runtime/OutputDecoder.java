// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

import java.util.List;

/** Turns the raw float outputs of one or more views into the manifest's output kind (embedding or top-K labels). */
public final class OutputDecoder {
    private final ModelManifest.Output out;
    private final List<String> labels;

    public OutputDecoder(ModelPackage pkg) {
        this.out = pkg.manifest.output;
        this.labels = pkg.labels();
    }

    public RunResult decode(List<float[]> views) {
        if (out.kind == ModelManifest.Output.Kind.EMBEDDING) {
            if (views.get(0).length != out.dim)
                throw new IllegalStateException("model output has " + views.get(0).length + " values, manifest says dim " + out.dim);
            return RunResult.embedding(PostProcess.combineEmbeddings(views, out.normalize));
        }
        float[] logits = PostProcess.combineEmbeddings(views, false); // average logits across views
        float[] scores = out.softmax ? PostProcess.softmax(logits) : logits;
        return RunResult.labels(PostProcess.topK(scores, labels, out.topK));
    }
}
