// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import android.content.Context;

import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

/**
 * Runner factory of the {@code nnapi} flavor (LiteRT 1.x classic Interpreter, for 32-bit TVs). For float32 and uint8
 * input alike:
 * <ul>
 *   <li>npu → {@link InterpreterRunner} with the NNAPI delegate ({@link NnApiHook}), XNNPACK if the delegate fails;</li>
 *   <li>cpu → {@link InterpreterRunner} on XNNPACK;</li>
 *   <li>gpu → unsupported in this flavor (null), so the selector moves on.</li>
 * </ul>
 * Same class name and constructor as the {@code litert2} flavor, so shared code does not depend on the flavor.
 */
public final class LiteRtRunnerFactory implements RunnerSelector.Factory {
    private final int cpuThreads;
    private final NnApiHook nnapi = new NnApiHook();

    /** {@code ctx} is unused here (kept for signature parity with the litert2 flavor). */
    public LiteRtRunnerFactory(Context ctx, int cpuThreads) { this.cpuThreads = cpuThreads; }

    /** This build flavor's name; a recipe's {@code node.flavor} must equal it. */
    public static String flavor() { return "nnapi"; }

    /** Accelerators this flavor's runtime can use (reported to the hub as the node's "accelerators"). */
    public static java.util.List<String> accelerators() { return java.util.List.of("npu", "cpu"); }

    @Override public ModelRunner create(ModelPackage pkg, ModelManifest.Accelerator acc) {
        switch (acc) {
            case NPU: return new InterpreterRunner(pkg, cpuThreads, nnapi);
            case CPU: return new InterpreterRunner(pkg, cpuThreads);
            default: return null;
        }
    }
}
