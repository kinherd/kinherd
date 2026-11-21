// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import android.content.Context;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

/**
 * Runner factory of the {@code litert2} flavor (LiteRT 2.3.2, the phone build). Maps a manifest accelerator to a runner:
 * <ul>
 *   <li>float32: gpu / npu / cpu → {@link CompiledModelRunner} on that accelerator;</li>
 *   <li>uint8: cpu → {@link InterpreterRunner} (XNNPACK); gpu / npu unsupported (null): CompiledModel has no uint8
 *       tensors and LiteRT 2.3.2's Interpreter has no delegate API. Use the {@code nnapi} flavor for NNAPI.</li>
 * </ul>
 */
public final class LiteRtRunnerFactory implements RunnerSelector.Factory {
    private final Context ctx;
    private final int cpuThreads;

    public LiteRtRunnerFactory(Context ctx, int cpuThreads) { this.ctx = ctx.getApplicationContext(); this.cpuThreads = cpuThreads; }

    /** This build flavor's name; a recipe's {@code node.flavor} must equal it. */
    public static String flavor() { return "litert2"; }

    /** Accelerators this flavor's runtime can use (reported to the hub as the node's "accelerators"). */
    public static java.util.List<String> accelerators() { return java.util.List.of("gpu", "npu", "cpu"); }

    @Override public ModelRunner create(ModelPackage pkg, ModelManifest.Accelerator acc) {
        boolean flt = pkg.manifest.input.dtype == ModelManifest.DType.FLOAT32;
        switch (acc) {
            case GPU: return flt ? new CompiledModelRunner(ctx, pkg, com.google.ai.edge.litert.Accelerator.GPU) : null;
            case NPU: return flt ? new CompiledModelRunner(ctx, pkg, com.google.ai.edge.litert.Accelerator.NPU) : null;
            case CPU: return flt ? new CompiledModelRunner(ctx, pkg, com.google.ai.edge.litert.Accelerator.CPU)
                                 : new InterpreterRunner(pkg, cpuThreads);
            default: return null;
        }
    }
}
