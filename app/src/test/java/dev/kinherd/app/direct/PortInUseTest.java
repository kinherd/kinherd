// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

import java.net.BindException;
import java.net.ServerSocket;

/** A direct port another app holds is told apart from other failures, and the bind is retried with backoff (A3-10). */
public class PortInUseTest {
    @Test public void aTakenPortIsRecognised() throws Exception {
        try (ServerSocket a = new ServerSocket(0)) {
            try (ServerSocket b = new ServerSocket(a.getLocalPort())) {
                throw new AssertionError("second bind worked");
            } catch (BindException e) {
                assertTrue(DirectNode.portInUse(e));
                assertTrue(DirectNode.portInUse(new java.io.IOException("start failed", e))); // wrapped, as NanoHTTPD does
            }
        }
        assertTrue(DirectNode.portInUse(new java.io.IOException("bind failed: EADDRINUSE (Address already in use)")));
        assertFalse(DirectNode.portInUse(new java.io.IOException("certificate expired")));
        assertFalse(DirectNode.portInUse(null));
    }

    @Test public void retriesBackOffToTenMinutes() {
        assertEquals(15_000, DirectNode.retryDelayMs(0));
        assertEquals(30_000, DirectNode.retryDelayMs(1));
        assertEquals(10 * 60_000, DirectNode.retryDelayMs(6));
        assertEquals(10 * 60_000, DirectNode.retryDelayMs(1000));
    }
}
