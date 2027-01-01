// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;

import org.junit.Test;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.List;
import java.util.Queue;

/** A result reaches a screen only while the screen has its view. */
public class ScreenCallbackTest {
    private final Queue<Runnable> main = new ArrayDeque<>();
    private final List<String> got = new ArrayList<>();
    private boolean view = true;
    /** Like Fragment.getString: throws when the screen is gone. */
    private final ScreenCallback<String> saved = new ScreenCallback<>(main::add, () -> view, r -> {
        if (!view) throw new IllegalStateException("not attached to a context");
        got.add(r);
    });

    private void runMain() { for (Runnable r; (r = main.poll()) != null; ) r.run(); }

    @Test public void runsOnTheMainThread() {
        saved.accept("a");
        assertEquals(List.of(), got);
        runMain();
        assertEquals(List.of("a"), got);
    }

    @Test public void dropsAResultWhenTheViewIsGone() {
        saved.accept("a");
        view = false; // Back, after the result was posted and before it runs
        runMain();
        saved.accept("b");
        runMain();
        assertEquals(List.of(), got);
    }

    @Test public void runsAgainWhenTheViewIsBack() {
        view = false;
        saved.accept("a");
        runMain();
        saved.accept("b");
        view = true; // the screen came back from under another one before "b" runs
        runMain();
        assertEquals(List.of("b"), got);
    }
}
