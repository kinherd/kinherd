// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import android.content.Context;
import android.graphics.Bitmap;

import com.google.ai.edge.litert.Accelerator;
import com.google.ai.edge.litert.CompiledModel;
import com.google.ai.edge.litert.Environment;
import com.google.ai.edge.litert.TensorBuffer;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

/**
 * LiteRT 2 {@link CompiledModel} on one accelerator (GPU, NPU or CPU). Float32 input only: the CompiledModel API has
 * no uint8 tensor type, so quantised packages go to {@link InterpreterRunner}. Ported from the MVP's ClipEncoder with
 * unchanged preprocessing, so clip-two-view embeddings are identical.
 */
public final class CompiledModelRunner implements ModelRunner {
    private final Context ctx;
    private final ModelPackage pkg;
    private final Accelerator acc;
    private final TileRenderer tiles;
    private final OutputDecoder decoder;
    private final float[] img;
    private Environment env;
    private CompiledModel cm;
    private List<TensorBuffer> ins, outs;

    public CompiledModelRunner(Context ctx, ModelPackage pkg, Accelerator acc) {
        if (pkg.manifest.input.dtype != ModelManifest.DType.FLOAT32) throw new IllegalArgumentException("CompiledModelRunner needs float32 input");
        this.ctx = ctx; this.pkg = pkg; this.acc = acc;
        ModelManifest.Input in = pkg.manifest.input;
        this.tiles = new TileRenderer(in.size, in.preprocess);
        this.decoder = new OutputDecoder(pkg);
        this.img = new float[3 * in.size * in.size];
    }

    @Override public void load() throws Exception {
        if (!pkg.modelFile.isFile()) throw new IllegalStateException("model missing: " + pkg.modelFile);
        env = Environment.create(ctx);
        cm = CompiledModel.Companion.create(pkg.modelFile.getAbsolutePath(), new CompiledModel.Options(acc), env);
        ins = cm.createInputBuffers(0);
        outs = cm.createOutputBuffers(0);
    }

    @Override public RunResult run(Bitmap image) throws Exception { return run(image, new Timings()); }

    @Override public RunResult run(Bitmap image, Timings t) throws Exception {
        ModelManifest.Input in = pkg.manifest.input;
        float[] mean = in.mean(), std = in.std();
        List<float[]> views = new ArrayList<>(2);
        long m = Timings.now();
        List<int[]> rendered = tiles.render(image);
        m = t.since(Timings.RENDER, m);
        for (int[] px : rendered) {
            PixelPacker.packFloat(px, in.layout, mean, std, img);
            ins.get(0).writeFloat(img);
            m = t.since(Timings.PACK, m);
            cm.run(ins, outs, 0);
            m = t.since(Timings.INVOKE, m);
            views.add(outs.get(0).readFloat()); // on the GPU this waits for the run to finish
            m = t.since(Timings.READOUT, m);
        }
        RunResult r = decoder.decode(views);
        t.since(Timings.POSTPROCESS, m);
        return r;
    }

    @Override public void unload() {
        for (List<TensorBuffer> l : Arrays.asList(ins, outs)) if (l != null) for (TensorBuffer b : l) closeQuietly(b);
        closeQuietly(cm);
        closeQuietly(env);
        ins = outs = null; cm = null; env = null;
        tiles.release();
    }

    @Override public String backend() { return "litert-" + acc.name().toLowerCase(java.util.Locale.ROOT); }

    private static void closeQuietly(AutoCloseable c) {
        if (c != null) try { c.close(); } catch (Throwable ignored) {}
    }
}
