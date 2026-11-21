// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import java.util.ArrayList;
import java.util.List;

/** Pure output math: L2 normalisation, view averaging, dequantisation, softmax and top-K. */
public final class PostProcess {
    private PostProcess() {}

    /** L2-normalised copy (same arithmetic as the MVP's ClipEncoder, so vectors stay bit-identical). */
    public static float[] normalize(float[] v) {
        double s = 0;
        for (float f : v) s += f * f;
        double inv = 1 / (Math.sqrt(s) + 1e-9);
        float[] o = new float[v.length];
        for (int i = 0; i < v.length; i++) o[i] = (float) (v[i] * inv);
        return o;
    }

    /**
     * Combines per-view embeddings. With {@code normalize}, each view is normalised, the views are summed and the sum
     * normalised again (CLIP two-view); without, the views are averaged.
     */
    public static float[] combineEmbeddings(List<float[]> views, boolean normalize) {
        int n = views.get(0).length;
        float[] sum = new float[n];
        for (float[] raw : views) {
            if (raw.length != n) throw new IllegalArgumentException("views differ in length");
            float[] v = normalize ? normalize(raw) : raw;
            for (int k = 0; k < n; k++) sum[k] = sum[k] + v[k];
        }
        if (normalize) return normalize(sum);
        for (int k = 0; k < n; k++) sum[k] /= views.size();
        return sum;
    }

    /** Dequantises unsigned 8-bit values: (q − zeroPoint) × scale. A scale ≤ 0 means "not quantised": q/255. */
    public static float[] dequantizeUint8(byte[] q, float scale, int zeroPoint) {
        float[] o = new float[q.length];
        for (int i = 0; i < q.length; i++) {
            int v = q[i] & 0xff;
            o[i] = scale > 0 ? (v - zeroPoint) * scale : v / 255f;
        }
        return o;
    }

    /** Dequantises signed 8-bit values: (q − zeroPoint) × scale. */
    public static float[] dequantizeInt8(byte[] q, float scale, int zeroPoint) {
        float[] o = new float[q.length];
        for (int i = 0; i < q.length; i++) o[i] = (q[i] - zeroPoint) * (scale > 0 ? scale : 1f);
        return o;
    }

    /** Numerically stable softmax. */
    public static float[] softmax(float[] x) {
        float max = Float.NEGATIVE_INFINITY;
        for (float f : x) max = Math.max(max, f);
        double sum = 0;
        double[] e = new double[x.length];
        for (int i = 0; i < x.length; i++) { e[i] = Math.exp(x[i] - max); sum += e[i]; }
        float[] o = new float[x.length];
        for (int i = 0; i < x.length; i++) o[i] = (float) (e[i] / sum);
        return o;
    }

    /**
     * The {@code k} highest scores with their labels, best first (ties keep label order). Scores beyond the label
     * list are named {@code "#<index>"} so a mismatched labels file is visible rather than silently truncated.
     */
    public static List<RunResult.Label> topK(float[] scores, List<String> labels, int k) {
        // Insertion into a k-long sorted array: O(n·k) with no boxing (k is small, n is e.g. 1000 ImageNet classes).
        int n = Math.min(Math.max(k, 0), scores.length), size = 0;
        int[] best = new int[n];
        if (n == 0) return new ArrayList<>();
        for (int i = 0; i < scores.length; i++) {
            float v = scores[i];
            if (size == n && !(Float.compare(v, scores[best[n - 1]]) > 0)) continue; // ties keep the earlier index
            int p = size < n ? size++ : n - 1;
            while (p > 0 && Float.compare(v, scores[best[p - 1]]) > 0) { best[p] = best[p - 1]; p--; }
            best[p] = i;
        }
        List<RunResult.Label> out = new ArrayList<>(size);
        for (int i = 0; i < size; i++) {
            int j = best[i];
            out.add(new RunResult.Label(j < labels.size() ? labels.get(j) : "#" + j, scores[j]));
        }
        return out;
    }
}
