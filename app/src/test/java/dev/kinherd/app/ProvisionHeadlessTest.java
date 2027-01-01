// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import android.content.Context;
import android.content.ContextWrapper;

import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

/** The service start and the opened app both look for provisioning files; only one of them may act on a request. */
public class ProvisionHeadlessTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    @Test public void theSecondCallerLooksForTheFilesWhenTheFirstIsDone() throws Exception {
        CountDownLatch first = new CountDownLatch(1), second = new CountDownLatch(2), go = new CountDownLatch(1);
        AtomicInteger asked = new AtomicInteger();
        Context app = new ContextWrapper(null) {
            @Override public Context getApplicationContext() { return this; }
            @Override public File getExternalFilesDir(String type) {
                asked.incrementAndGet();
                first.countDown();
                second.countDown();
                try { go.await(20, TimeUnit.SECONDS); } catch (InterruptedException e) { Thread.currentThread().interrupt(); }
                return tmp.getRoot();
            }
        };
        Thread a = new Thread(() -> NodePairing.provisionHeadless(app)), b = new Thread(() -> NodePairing.provisionHeadless(app));
        a.start();
        assertTrue(first.await(10, TimeUnit.SECONDS));
        b.start();
        try {
            assertFalse("both looked at the same time", second.await(500, TimeUnit.MILLISECONDS));
        } finally {
            go.countDown();
        }
        a.join(10_000);
        b.join(10_000);
        assertEquals(2, asked.get());
    }
}
