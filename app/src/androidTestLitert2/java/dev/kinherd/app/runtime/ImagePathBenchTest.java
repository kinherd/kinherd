// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import android.content.Context;
import android.graphics.Bitmap;
import android.util.Log;

import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import dev.kinherd.app.api.BitmapImageDecoder;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;
import org.junit.runner.RunWith;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.nio.ByteBuffer;
import java.util.Arrays;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Times the non-model stages of an image run (decode, render, pack, output readback, post-processing) on the device:
 * a CLIP-sized 336 two-view input without a model, and the whole CompiledModel runner on the CPU with the bundled
 * reference CNN. Results go to logcat ({@code adb logcat -s imagebench}); the test only fails on errors.
 */
@RunWith(AndroidJUnit4.class)
public class ImagePathBenchTest {
    private static final String TAG = "imagebench";
    private static final int RUNS = 15;
    private static final float[] CLIP_MEAN = {0.48145466f, 0.4578275f, 0.40821073f}, CLIP_STD = {0.26862954f, 0.26130258f, 0.27577711f};

    /** A 4032×3024 photo-like JPEG (gradients plus noise, so the encoder cannot shortcut). */
    static byte[] photoJpeg(int w, int h) {
        int[] px = new int[w * h];
        int s = 12345;
        for (int y = 0; y < h; y++)
            for (int x = 0; x < w; x++) {
                s = s * 1103515245 + 12345;
                int n = (s >>> 24) & 0x1f;
                px[y * w + x] = 0xff000000 | (((x * 255 / w) ^ n) << 16) | (((y * 255 / h) + n & 0xff) << 8) | ((x + y) / 16 & 0xff);
            }
        Bitmap b = Bitmap.createBitmap(px, w, h, Bitmap.Config.ARGB_8888);
        ByteArrayOutputStream o = new ByteArrayOutputStream();
        b.compress(Bitmap.CompressFormat.JPEG, 90, o);
        b.recycle();
        return o.toByteArray();
    }

    static double p50(double[] v) { double[] c = v.clone(); Arrays.sort(c); return c[c.length / 2]; }

    static String row(Map<String, double[]> m) {
        StringBuilder b = new StringBuilder();
        for (Map.Entry<String, double[]> e : m.entrySet()) b.append(String.format(java.util.Locale.ROOT, "%s %.2f ms; ", e.getKey(), p50(e.getValue())));
        return b.toString();
    }

    @Test public void clipStages() throws Exception {
        byte[] jpeg = photoJpeg(4032, 3024);
        BitmapImageDecoder dec = new BitmapImageDecoder();
        TileRenderer tiles = new TileRenderer(336, ModelManifest.Preprocess.CLIP_TWO_VIEW);
        float[] in = new float[3 * 336 * 336];
        Map<String, double[]> ms = new LinkedHashMap<>();
        for (String k : new String[]{"decode 12MP jpeg", "ipc copy 2016x1512", "render 2 views", "pack 2 views", "normalize+combine", "bench probe 640x480"}) ms.put(k, new double[RUNS]);
        for (int i = -3; i < RUNS; i++) {
            long t0 = System.nanoTime();
            Bitmap bmp = dec.decode(jpeg, 1024);
            long t1 = System.nanoTime();
            ByteBuffer raw = ByteBuffer.allocateDirect(bmp.getByteCount());
            bmp.copyPixelsToBuffer(raw);
            raw.rewind();
            long t2 = System.nanoTime();
            Bitmap ipc = Bitmap.createBitmap(bmp.getWidth(), bmp.getHeight(), Bitmap.Config.ARGB_8888);
            ipc.copyPixelsFromBuffer(raw);
            long t3 = System.nanoTime();
            List<int[]> views = tiles.render(ipc);
            long t4 = System.nanoTime();
            for (int[] v : views) PixelPacker.packFloat(v, ModelManifest.Layout.NCHW, CLIP_MEAN, CLIP_STD, in);
            long t5 = System.nanoTime();
            float[] a = new float[768], b = new float[768];
            for (int k = 0; k < 768; k++) { a[k] = in[k]; b[k] = in[k + 768]; }
            PostProcess.combineEmbeddings(Arrays.asList(a, b), true);
            long t6 = System.nanoTime();
            probe(i).recycle();
            long t7 = System.nanoTime();
            bmp.recycle(); ipc.recycle();
            if (i < 0) continue;
            double[][] d = {{t1 - t0}, {t3 - t2}, {t4 - t3}, {t5 - t4}, {t6 - t5}, {t7 - t6}};
            int j = 0;
            for (double[] x : ms.values()) x[i] = d[j++][0] / 1e6;
        }
        Log.i(TAG, "clip336 (" + jpeg.length / 1024 + " KiB jpeg): " + row(ms));
        tiles.release();
    }

    /** Same pixels as the recipe benchmark's probe (AndroidRecipeEnv). */
    static Bitmap probe(int seed) {
        int w = 640, h = 480;
        int[] px = new int[w * h];
        for (int y = 0; y < h; y++)
            for (int x = 0; x < w; x++) {
                int r = x * 255 / w, g = y * 255 / h, b = (Math.abs(x - (seed * 37 + 100) % w) < 24) ? 255 : (x + y + seed) & 0xff;
                px[y * w + x] = 0xff000000 | (r << 16) | (g << 8) | b;
            }
        return Bitmap.createBitmap(px, w, h, Bitmap.Config.ARGB_8888);
    }

    /** Reused pixel arrays give the same tiles as a fresh renderer per image (the old allocation), image after image. */
    @Test public void reusedTilesMatchFreshOnes() throws Exception {
        TileRenderer reused = new TileRenderer(336, ModelManifest.Preprocess.CLIP_TWO_VIEW);
        Bitmap[] imgs = {new BitmapImageDecoder().decode(photoJpeg(4032, 3024), 1024), probe(3), probe(7),
                Bitmap.createScaledBitmap(probe(1), 300, 900, true)};
        try {
            for (int round = 0; round < 2; round++)
                for (Bitmap b : imgs) {
                    TileRenderer fresh = new TileRenderer(336, ModelManifest.Preprocess.CLIP_TWO_VIEW);
                    List<int[]> want = fresh.render(b), got = reused.render(b);
                    org.junit.Assert.assertEquals(want.size(), got.size());
                    for (int v = 0; v < want.size(); v++)
                        org.junit.Assert.assertArrayEquals("view " + v + " of " + b.getWidth() + "x" + b.getHeight(), want.get(v), got.get(v));
                    fresh.release();
                }
        } finally {
            reused.release();
            for (Bitmap b : imgs) b.recycle();
        }
    }

    @Test public void compiledModelCpuRunner() throws Exception {
        Context ctx = InstrumentationRegistry.getInstrumentation().getTargetContext();
        File dir = new File(ctx.getCacheDir(), "imagebench");
        dir.mkdirs();
        File model = new File(dir, "ref.tflite");
        try (InputStream is = ctx.getAssets().open("refmodels/aigw-ref-cnn-v1.tflite"); FileOutputStream os = new FileOutputStream(model)) {
            byte[] buf = new byte[65536];
            for (int n; (n = is.read(buf)) > 0; ) os.write(buf, 0, n);
        }
        JSONObject mf = new JSONObject().put("schema", 1).put("id", "ref").put("version", "1").put("task", "image-embedding").put("file", "ref.tflite")
                .put("sha256", "0".repeat(64)).put("runtime", "litert").put("accelerators", new JSONArray().put("cpu")).put("memoryMB", 10)
                .put("input", new JSONObject().put("kind", "image").put("size", 224).put("preprocess", "clip-two-view").put("layout", "NHWC")
                        .put("dtype", "float32").put("mean", new JSONArray().put(0.48).put(0.46).put(0.41)).put("std", new JSONArray().put(0.27).put(0.26).put(0.28)))
                .put("output", new JSONObject().put("kind", "embedding").put("dim", 10).put("normalize", true));
        ModelPackage pkg = new ModelPackage(ModelManifest.parse(mf.toString()), dir, null);
        CompiledModelRunner r = new CompiledModelRunner(ctx, pkg, com.google.ai.edge.litert.Accelerator.CPU);
        r.load();
        Bitmap img = new BitmapImageDecoder().decode(photoJpeg(4032, 3024), 1024);
        Map<String, double[]> ms = new LinkedHashMap<>();
        try {
            for (int i = -3; i < RUNS; i++) {
                Timings t = new Timings();
                r.run(img, t);
                if (i < 0) continue;
                for (Map.Entry<String, Double> e : t.ms().entrySet()) ms.computeIfAbsent(e.getKey(), k -> new double[RUNS])[i] = e.getValue();
            }
        } finally { r.unload(); img.recycle(); }
        Log.i(TAG, "ref-cnn cpu runner: " + row(ms));
    }
}
