// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import dev.kinherd.app.model.ModelPackage;

import org.tensorflow.lite.Interpreter;
import org.tensorflow.lite.nnapi.NnApiDelegate;

/**
 * NNAPI delegate for the {@code nnapi} flavor: fp16 allowed for float models (unless a recipe sets
 * {@code allowFp16: false}), and when the manifest (or an applied recipe) names an
 * {@code nnapiAccelerator} (e.g. {@code "mtk-mdla_shim"}) NNAPI's own CPU fallback is disabled so the model really
 * runs on that accelerator (or fails to load, and {@link InterpreterRunner} falls back to XNNPACK).
 */
final class NnApiHook implements InterpreterRunner.DelegateHook {
    @Override public AutoCloseable attach(Interpreter.Options o, ModelPackage pkg) {
        String acc = pkg.nnapiAccelerator();
        NnApiDelegate.Options no = new NnApiDelegate.Options()
                .setAllowFp16(pkg.tweaks.allowFp16 == null || pkg.tweaks.allowFp16)
                .setExecutionPreference(NnApiDelegate.Options.EXECUTION_PREFERENCE_SUSTAINED_SPEED);
        if (acc != null) no.setAcceleratorName(acc).setUseNnapiCpu(false);
        NnApiDelegate d = new NnApiDelegate(no);
        o.addDelegate(d);
        return d;
    }

    @Override public String label(ModelPackage pkg) {
        String acc = pkg.nnapiAccelerator();
        return "nnapi" + (acc == null ? "" : ":" + acc);
    }
}
