// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import org.junit.After;
import org.junit.Test;

import java.io.IOException;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.LinkedBlockingQueue;
import java.util.concurrent.TimeUnit;

/** A slow hub holds up only the question, not the other actions; its answer takes its turn among them. */
public class HubAskTest {
    private final ExecutorService net = Executors.newSingleThreadExecutor(r -> new Thread(r, "net"));
    private final ExecutorService actions = Executors.newSingleThreadExecutor(r -> new Thread(r, "actions"));
    private final HubAsk hub = new HubAsk(net, actions);
    private final LinkedBlockingQueue<String> seen = new LinkedBlockingQueue<>();

    @After public void stop() { net.shutdownNow(); actions.shutdownNow(); }

    private void say(String what) { seen.add(Thread.currentThread().getName() + ": " + what); }

    private String next() throws InterruptedException { return seen.poll(5, TimeUnit.SECONDS); }

    @Test public void otherActionsRunWhileTheHubIsSlow() throws Exception {
        CountDownLatch answer = new CountDownLatch(1);
        actions.execute(() -> hub.ask(() -> { say("asked"); answer.await(); return "keys"; }, (a, e) -> say("got " + a)));
        assertEquals("net: asked", next());
        actions.execute(() -> say("saved a setting"));
        assertEquals("actions: saved a setting", next());
        answer.countDown();
        assertEquals("actions: got keys", next());
    }

    @Test public void aFailureIsAnAnswerToo() throws Exception {
        for (Exception why : List.of(new IOException("timeout"), new IllegalArgumentException("bad address"))) {
            hub.ask(() -> { throw why; }, (a, e) -> say(a + " " + e.getMessage()));
            assertEquals("actions: null " + why.getMessage(), next());
        }
        assertTrue(seen.isEmpty());
    }
}
