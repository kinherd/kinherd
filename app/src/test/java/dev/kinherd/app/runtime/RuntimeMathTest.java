// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.model.ModelManifest.Layout;
import dev.kinherd.app.model.ModelManifest.Preprocess;

import org.junit.Test;

import java.util.List;

public class RuntimeMathTest {

    @Test public void normalizeGivesUnitLength() {
        float[] v = PostProcess.normalize(new float[]{3, 4});
        assertEquals(0.6f, v[0], 1e-6);
        assertEquals(0.8f, v[1], 1e-6);
    }

    @Test public void twoViewCombineMatchesMvpArithmetic() {
        float[] a = {1, 2, 3}, c = {3, 1, 0};
        float[] na = PostProcess.normalize(a), nc = PostProcess.normalize(c);
        float[] sum = new float[3];
        for (int k = 0; k < 3; k++) sum[k] = na[k] + nc[k];
        assertArrayEquals(PostProcess.normalize(sum), PostProcess.combineEmbeddings(List.of(a, c), true), 0f);
        assertArrayEquals(new float[]{2, 1.5f, 1.5f}, PostProcess.combineEmbeddings(List.of(a, c), false), 0f);
    }

    @Test public void dequantizes() {
        assertArrayEquals(new float[]{-0.5f, 0f, 63.5f},
                PostProcess.dequantizeUint8(new byte[]{(byte) 127, (byte) 128, (byte) 255}, 0.5f, 128), 1e-6f);
        assertArrayEquals(new float[]{0f, 1f}, PostProcess.dequantizeUint8(new byte[]{0, (byte) 255}, 0, 0), 1e-6f);
        assertArrayEquals(new float[]{-1.25f, 0f}, PostProcess.dequantizeInt8(new byte[]{-128, -3}, 0.01f, -3), 1e-6f);
    }

    @Test public void softmaxSumsToOneAndIsStable() {
        float[] s = PostProcess.softmax(new float[]{1000, 1000, 999});
        assertEquals(1.0, s[0] + s[1] + s[2], 1e-6);
        assertEquals(s[0], s[1], 0f);
        assertTrue(s[2] < s[0]);
    }

    @Test public void topKOrdersAndNamesUnknownIndices() {
        List<RunResult.Label> l = PostProcess.topK(new float[]{0.1f, 0.7f, 0.2f, 0.7f}, List.of("a", "b", "c"), 3);
        assertEquals(3, l.size());
        assertEquals("b", l.get(0).label);   // tie with #3 keeps index order
        assertEquals("#3", l.get(1).label);
        assertEquals("c", l.get(2).label);
        assertEquals(1, PostProcess.topK(new float[]{1}, List.of("x"), 5).size());
    }

    @Test public void topKMatchesAFullSortOnQuantisedScores() {
        java.util.Random r = new java.util.Random(7);
        float[] s = new float[1000];
        for (int i = 0; i < s.length; i++) s[i] = r.nextInt(40) / 8f; // many ties, like dequantised uint8 logits
        Integer[] idx = new Integer[s.length];
        for (int i = 0; i < idx.length; i++) idx[i] = i;
        java.util.Arrays.sort(idx, (x, y) -> s[x] != s[y] ? Float.compare(s[y], s[x]) : Integer.compare(x, y));
        List<RunResult.Label> l = PostProcess.topK(s, List.of(), 5);
        for (int i = 0; i < 5; i++) assertEquals("#" + idx[i], l.get(i).label);
        assertEquals(0, PostProcess.topK(s, List.of(), 0).size());
    }

    @Test public void packsFloatNchwAndNhwc() {
        int[] px = {0xFF102030, 0xFFFFFFFF};
        float[] mean = {0.5f, 0.5f, 0.5f}, std = {0.5f, 0.5f, 0.5f};
        float[] nchw = new float[6], nhwc = new float[6];
        PixelPacker.packFloat(px, Layout.NCHW, mean, std, nchw);
        PixelPacker.packFloat(px, Layout.NHWC, mean, std, nhwc);
        float r = 0x10 / 255f * 2 - 1;
        assertEquals(r, nchw[0], 1e-6);
        assertEquals(1f, nchw[1], 1e-6);        // second pixel, red
        assertEquals(0x20 / 255f * 2 - 1, nchw[2], 1e-6); // first pixel, green
        assertEquals(r, nhwc[0], 1e-6);
        assertEquals(0x20 / 255f * 2 - 1, nhwc[1], 1e-6);
        assertEquals(0x30 / 255f * 2 - 1, nhwc[2], 1e-6);
    }

    @Test public void packsUint8() {
        byte[] o = new byte[6];
        PixelPacker.packUint8(new int[]{0xFF102030, 0xFFFF0001}, Layout.NHWC, o);
        assertArrayEquals(new byte[]{0x10, 0x20, 0x30, (byte) 0xFF, 0, 1}, o);
        PixelPacker.packUint8(new int[]{0xFF102030, 0xFFFF0001}, Layout.NCHW, o);
        assertArrayEquals(new byte[]{0x10, (byte) 0xFF, 0x20, 0, 0x30, 1}, o);
    }

    @Test public void clipTwoViewGeometry() {
        List<ViewGeometry.View> v = ViewGeometry.views(Preprocess.CLIP_TWO_VIEW, 1000, 500, 336);
        assertEquals(2, v.size());
        ViewGeometry.View box = v.get(0), crop = v.get(1);
        assertTrue(box.padded);
        assertEquals(0, box.dstL, 1e-4);
        assertEquals(84, box.dstT, 1e-4);
        assertEquals(252, box.dstB, 1e-4);
        assertEquals(250, crop.srcL);
        assertEquals(750, crop.srcR);
        assertEquals(336, crop.dstR, 0);
    }

    @Test public void singleViewModes() {
        assertEquals(1, ViewGeometry.views(Preprocess.CENTER_CROP, 10, 20, 4).size());
        ViewGeometry.View r = ViewGeometry.views(Preprocess.RESIZE, 10, 20, 4).get(0);
        assertEquals(20, r.srcB);
        assertEquals(4, r.dstB, 0);
    }
}
