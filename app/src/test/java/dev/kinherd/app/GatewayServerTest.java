// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertTrue;

import org.junit.Test;

import java.io.ByteArrayInputStream;
import java.net.Socket;

public class GatewayServerTest {
    @Test public void answersAreSentWithoutWaitingForAnAcknowledgement() {
        boolean[] noDelay = {false};
        new GatewayServer("127.0.0.1", 0, req -> null).createClientHandler(
                new Socket() { @Override public void setTcpNoDelay(boolean on) { noDelay[0] = on; } },
                new ByteArrayInputStream(new byte[0]));
        assertTrue(noDelay[0]);
    }
}
