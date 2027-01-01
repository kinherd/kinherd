// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.util.concurrent.Executor;
import java.util.function.BooleanSupplier;
import java.util.function.Consumer;

/**
 * A screen's answer to a result that may come after the screen is gone (Back, rotation): runs on the main thread, and
 * only if the screen has its view at that moment; otherwise the result is dropped. Whatever needs the screen, its
 * strings included, belongs inside {@code then}. Made with {@link BaseFragment#whileShown}.
 */
public final class ScreenCallback<T> implements Consumer<T> {
    private final Executor main;
    private final BooleanSupplier shown;
    private final Consumer<T> then;

    ScreenCallback(Executor main, BooleanSupplier shown, Consumer<T> then) { this.main = main; this.shown = shown; this.then = then; }

    /** Delivers the result, from any thread. */
    @Override public void accept(T result) { main.execute(() -> { if (shown.getAsBoolean()) then.accept(result); }); }
}
