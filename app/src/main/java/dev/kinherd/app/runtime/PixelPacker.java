// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import dev.kinherd.app.model.ModelManifest.Layout;

/**
 * Converts an ARGB_8888 pixel tile ({@code size × size}, row-major) into model input. Pure Java, so it is unit-tested.
 * The float path uses the MVP's exact arithmetic ({@code v * (1/(255·std)) − mean/std}) so CLIP embeddings stay identical.
 */
public final class PixelPacker {
    private PixelPacker() {}

    /** Float input: (v/255 − mean)/std per channel, in the given layout. {@code out} has length 3·size². */
    public static void packFloat(int[] px, Layout layout, float[] mean, float[] std, float[] out) {
        int n = px.length;
        float r0 = 1f / (255f * std[0]), r1 = 1f / (255f * std[1]), r2 = 1f / (255f * std[2]);
        float m0 = mean[0] / std[0], m1 = mean[1] / std[1], m2 = mean[2] / std[2];
        if (layout == Layout.NCHW) {
            for (int i = 0; i < n; i++) {
                int p = px[i];
                out[i] = ((p >> 16) & 0xff) * r0 - m0;
                out[n + i] = ((p >> 8) & 0xff) * r1 - m1;
                out[2 * n + i] = (p & 0xff) * r2 - m2;
            }
        } else {
            for (int i = 0; i < n; i++) {
                int p = px[i];
                out[3 * i] = ((p >> 16) & 0xff) * r0 - m0;
                out[3 * i + 1] = ((p >> 8) & 0xff) * r1 - m1;
                out[3 * i + 2] = (p & 0xff) * r2 - m2;
            }
        }
    }

    /** Unsigned 8-bit input: raw 0..255 RGB, in the given layout. {@code out} has length 3·size². */
    public static void packUint8(int[] px, Layout layout, byte[] out) {
        int n = px.length;
        for (int i = 0; i < n; i++) {
            int p = px[i];
            byte r = (byte) ((p >> 16) & 0xff), g = (byte) ((p >> 8) & 0xff), b = (byte) (p & 0xff);
            if (layout == Layout.NCHW) { out[i] = r; out[n + i] = g; out[2 * n + i] = b; }
            else { out[3 * i] = r; out[3 * i + 1] = g; out[3 * i + 2] = b; }
        }
    }
}
