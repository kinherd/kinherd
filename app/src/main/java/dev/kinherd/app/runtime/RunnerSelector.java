// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.runtime;

import dev.kinherd.app.model.ModelManifest.Accelerator;
import dev.kinherd.app.model.ModelPackage;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/**
 * Walks a package's {@code accelerators} preference list (or an applied recipe's, {@link ModelPackage#accelerators()}) and returns the first runner that loads. Each failed or
 * unsupported accelerator is recorded, so status can explain why a model ended up on the CPU.
 */
public final class RunnerSelector {

    /** Creates a runner for one accelerator, or returns null when this accelerator cannot handle the package at all. */
    public interface Factory {
        ModelRunner create(ModelPackage pkg, Accelerator acc);
    }

    /** The loaded runner, the accelerator that won, and notes on the ones that were skipped. */
    public static final class Selection {
        public final ModelRunner runner;
        public final Accelerator accelerator;
        public final List<String> skipped;

        Selection(ModelRunner runner, Accelerator accelerator, List<String> skipped) {
            this.runner = runner; this.accelerator = accelerator; this.skipped = Collections.unmodifiableList(skipped);
        }
    }

    private final Factory factory;

    public RunnerSelector(Factory factory) { this.factory = factory; }

    /** Loads the first workable runner; throws with every reason if none loads. */
    public Selection select(ModelPackage pkg) throws Exception {
        List<String> skipped = new ArrayList<>();
        for (Accelerator acc : pkg.accelerators()) { // the recipe's preference when one was applied
            ModelRunner r = factory.create(pkg, acc);
            if (r == null) { skipped.add(acc.wire + ": not supported for " + pkg.manifest.input.dtype.wire + " input"); continue; }
            try {
                r.load();
                return new Selection(r, acc, skipped);
            } catch (Throwable t) {
                r.unload();
                skipped.add(acc.wire + ": " + t.getClass().getSimpleName() + (t.getMessage() == null ? "" : " " + t.getMessage()));
            }
        }
        throw new Exception("no accelerator could load " + pkg.id() + " (" + String.join("; ", skipped) + ")");
    }
}
