// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import android.graphics.Bitmap;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

import org.tensorflow.lite.DataType;
import org.tensorflow.lite.Interpreter;
import org.tensorflow.lite.Tensor;

import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

/**
 * Classic TFLite/LiteRT {@link Interpreter}, shared by both build flavors (both ship {@code org.tensorflow.lite}).
 * Handles uint8 (quantised, raw 0–255) and float32 input, and float32 / uint8 / int8 outputs, dequantised with the
 * output tensor's own quantisation parameters (falling back to the manifest's {@code quantScale}/{@code quantZeroPoint}).
 *
 * <p>Without a {@link DelegateHook} it runs on the CPU with XNNPACK. With one (the {@code nnapi} flavor's NNAPI
 * delegate) the hook configures the options; if loading with the delegate fails, the runner falls back to XNNPACK
 * and says so in {@link #backend()}.
 */
public final class InterpreterRunner implements ModelRunner {

    /** Attaches an accelerator delegate to the interpreter options; flavor-specific (LiteRT 2.x has no delegate API). */
    public interface DelegateHook {
        /** Adds the delegate to {@code o} and returns it so the runner can close it after the interpreter; throws if unavailable. */
        AutoCloseable attach(Interpreter.Options o, ModelPackage pkg) throws Exception;

        /** Backend label while the delegate is in use, e.g. {@code "nnapi:mtk-mdla_shim"}. */
        String label(ModelPackage pkg);
    }

    private final ModelPackage pkg;
    private final int threads;
    private final DelegateHook hook;
    private final TileRenderer tiles;
    private final OutputDecoder decoder;
    private Interpreter interp;
    private AutoCloseable delegate;
    private String backend = "interpreter-xnnpack";
    private ByteBuffer in, out;
    private float[] floats;
    private byte[] bytes;

    public InterpreterRunner(ModelPackage pkg, int threads) { this(pkg, threads, null); }

    public InterpreterRunner(ModelPackage pkg, int threads, DelegateHook hook) {
        this.pkg = pkg;
        this.threads = pkg.tweaks.numThreads != null ? pkg.tweaks.numThreads : threads; // recipe tweak wins
        this.hook = hook;
        this.tiles = new TileRenderer(pkg.manifest.input.size, pkg.manifest.input.preprocess);
        this.decoder = new OutputDecoder(pkg);
    }

    @Override public void load() throws Exception {
        if (hook != null) {
            try {
                open(hook);
                backend = hook.label(pkg);
            } catch (Throwable t) {
                closeInterpreter();
                open(null);
                backend = "interpreter-xnnpack (" + hook.label(pkg) + " failed: " + t.getClass().getSimpleName() + ")";
            }
        } else {
            open(null);
        }
        ModelManifest.Input mi = pkg.manifest.input;
        Tensor it = interp.getInputTensor(0);
        DataType want = mi.dtype == ModelManifest.DType.UINT8 ? DataType.UINT8 : DataType.FLOAT32;
        if (it.dataType() != want) throw new IllegalStateException("input tensor is " + it.dataType() + ", manifest says " + mi.dtype.wire);
        int elems = 3 * mi.size * mi.size;
        if (it.numElements() != elems)
            throw new IllegalStateException("input tensor shape " + Arrays.toString(it.shape()) + " does not match size " + mi.size);
        in = ByteBuffer.allocateDirect(it.numBytes()).order(ByteOrder.nativeOrder());
        out = ByteBuffer.allocateDirect(interp.getOutputTensor(0).numBytes()).order(ByteOrder.nativeOrder());
        if (want == DataType.UINT8) bytes = new byte[elems]; else floats = new float[elems];
    }

    private void open(DelegateHook h) throws Exception {
        Interpreter.Options o = new Interpreter.Options();
        o.setNumThreads(threads);
        o.setUseXNNPACK(h == null);
        if (h != null) delegate = h.attach(o, pkg);
        Boolean mmap = pkg.tweaks.mmapModel;
        if (Boolean.FALSE.equals(mmap)) interp = new Interpreter(inMemory(pkg.modelFile), o); // recipe: mmapModel false
        else if (h != null || Boolean.TRUE.equals(mmap)) interp = new Interpreter(mapped(pkg.modelFile), o);
        else interp = new Interpreter(pkg.modelFile, o);
    }

    /**
     * The model as a read-only mapped buffer rather than a path. Given a path, TFLite mmaps the file itself and the
     * NNAPI delegate hands that file descriptor to the vendor driver, which runs in its own process. Models live on
     * external storage (FUSE), which vendor HALs may not read under SELinux (the TV's {@code mtk_hal_neuralnetworks}
     * is denied {@code fuse:file read}); NNAPI then silently falls back to its in-process CPU reference
     * implementation: ~9 s instead of ~20 ms per image. From a buffer, the constant tensors are passed by value and
     * the NNAPI runtime copies them into shared memory the driver can map.
     */
    static java.nio.MappedByteBuffer mapped(java.io.File f) throws java.io.IOException {
        try (java.io.RandomAccessFile raf = new java.io.RandomAccessFile(f, "r"); java.nio.channels.FileChannel ch = raf.getChannel()) {
            return ch.map(java.nio.channels.FileChannel.MapMode.READ_ONLY, 0, ch.size());
        }
    }

    /** The whole model copied into a direct buffer (recipe tweak {@code mmapModel: false}, for drivers that mis-handle mapped files). */
    static ByteBuffer inMemory(java.io.File f) throws java.io.IOException {
        try (java.io.RandomAccessFile raf = new java.io.RandomAccessFile(f, "r"); java.nio.channels.FileChannel ch = raf.getChannel()) {
            ByteBuffer b = ByteBuffer.allocateDirect((int) ch.size()).order(ByteOrder.nativeOrder());
            while (b.hasRemaining() && ch.read(b) > 0) { /* fill */ }
            b.rewind();
            return b;
        }
    }

    @Override public RunResult run(Bitmap image) throws Exception { return run(image, new Timings()); }

    @Override public RunResult run(Bitmap image, Timings t) throws Exception {
        ModelManifest.Input mi = pkg.manifest.input;
        List<float[]> views = new ArrayList<>(2);
        long m = Timings.now();
        List<int[]> rendered = tiles.render(image);
        m = t.since(Timings.RENDER, m);
        for (int[] px : rendered) {
            in.clear();
            if (bytes != null) { PixelPacker.packUint8(px, mi.layout, bytes); in.put(bytes); }
            else { PixelPacker.packFloat(px, mi.layout, mi.mean(), mi.std(), floats); in.asFloatBuffer().put(floats); }
            in.rewind();
            out.clear();
            m = t.since(Timings.PACK, m);
            interp.run(in, out);
            m = t.since(Timings.INVOKE, m);
            views.add(readOutput());
            m = t.since(Timings.POSTPROCESS, m);
        }
        RunResult r = decoder.decode(views);
        t.since(Timings.POSTPROCESS, m);
        return r;
    }

    private float[] readOutput() {
        Tensor t = interp.getOutputTensor(0);
        out.rewind();
        if (t.dataType() == DataType.FLOAT32) {
            float[] f = new float[t.numElements()];
            out.asFloatBuffer().get(f);
            return f;
        }
        byte[] q = new byte[t.numElements()];
        out.get(q);
        Tensor.QuantizationParams qp = t.quantizationParams();
        ModelManifest.Output mo = pkg.manifest.output;
        boolean own = qp != null && qp.getScale() > 0;
        float scale = own ? qp.getScale() : mo.quantScale;
        int zp = own ? qp.getZeroPoint() : mo.quantZeroPoint;
        if (t.dataType() == DataType.UINT8) return PostProcess.dequantizeUint8(q, scale, zp);
        if (t.dataType() == DataType.INT8) return PostProcess.dequantizeInt8(q, scale, zp);
        throw new IllegalStateException("unsupported output type " + t.dataType());
    }

    private void closeInterpreter() {
        if (interp != null) try { interp.close(); } catch (Throwable ignored) {}
        interp = null;
        if (delegate != null) try { delegate.close(); } catch (Throwable ignored) {} // after the interpreter
        delegate = null;
    }

    @Override public void unload() {
        closeInterpreter();
        in = out = null;
        tiles.release();
    }

    @Override public String backend() { return backend; }
}
