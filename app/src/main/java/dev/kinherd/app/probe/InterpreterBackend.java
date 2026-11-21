// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import org.tensorflow.lite.Interpreter;

import java.io.File;
import java.io.RandomAccessFile;
import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.nio.channels.FileChannel;

/**
 * Probe backend over the classic {@link Interpreter} (both flavors): XNNPACK on the CPU ({@code interpreter-xnnpack}),
 * or with a delegate a subclass attaches (the nnapi flavor's NNAPI). The model is passed as a mapped buffer, as
 * {@code InterpreterRunner} does for delegates. Inputs stay zeroed: only the timing matters.
 */
public class InterpreterBackend implements ProbeBench.Backend {
    private final String name, runtime;
    private final int threads;

    public InterpreterBackend(String name, String runtime, int threads) { this.name = name; this.runtime = runtime; this.threads = threads; }

    @Override public String name() { return name; }
    @Override public String runtime() { return runtime; }
    @Override public int threads() { return threads; }

    /** Adds a delegate to {@code o} and returns it (closed after the interpreter), or null for XNNPACK. */
    protected AutoCloseable attach(Interpreter.Options o) throws Exception { return null; }

    @Override public ProbeBench.Session open(File model, int floatInputs) throws Exception {
        Interpreter.Options o = new Interpreter.Options();
        o.setNumThreads(threads);
        AutoCloseable d = attach(o);
        o.setUseXNNPACK(d == null);
        Interpreter ip;
        try (RandomAccessFile raf = new RandomAccessFile(model, "r"); FileChannel ch = raf.getChannel()) {
            ip = new Interpreter(ch.map(FileChannel.MapMode.READ_ONLY, 0, ch.size()), o);
        } catch (Throwable t) {
            if (d != null) try { d.close(); } catch (Throwable ignored) {}
            throw t;
        }
        ByteBuffer in = ByteBuffer.allocateDirect(ip.getInputTensor(0).numBytes()).order(ByteOrder.nativeOrder());
        ByteBuffer out = ByteBuffer.allocateDirect(ip.getOutputTensor(0).numBytes()).order(ByteOrder.nativeOrder());
        return new ProbeBench.Session() {
            @Override public void invoke() { in.rewind(); out.rewind(); ip.run(in, out); }
            @Override public void close() {
                ip.close();
                if (d != null) try { d.close(); } catch (Throwable ignored) {}
            }
        };
    }
}
