// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

/** The hub link's revocation fields (docs/REVOCATION.md): welcome "revocations" and run "otherOwner". */
public class RevocationProtocolTest {
    @Test public void parsesTheNewFields() throws Exception {
        NodeProtocol.Welcome w = (NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\",\"hub\":\"h\",\"heartbeatSec\":30,\"revocations\":true}");
        assertTrue(w.revocations);
        assertFalse(((NodeProtocol.Welcome) NodeProtocol.parse("{\"type\":\"welcome\",\"hub\":\"h\",\"heartbeatSec\":30}")).revocations);
        NodeProtocol.Run r = (NodeProtocol.Run) NodeProtocol.parse("{\"type\":\"run\",\"id\":\"1\",\"model\":\"clip\",\"bodyB64\":\"AQ==\",\"otherOwner\":true}");
        assertTrue(r.otherOwner);
        org.junit.Assert.assertNull("absent: the frame did not say", ((NodeProtocol.Run) NodeProtocol.parse("{\"type\":\"run\",\"id\":\"1\",\"model\":\"clip\",\"bodyB64\":\"AQ==\"}")).otherOwner);
        assertFalse(((NodeProtocol.Run) NodeProtocol.parse("{\"type\":\"run\",\"id\":\"1\",\"model\":\"clip\",\"bodyB64\":\"AQ==\",\"otherOwner\":false}")).otherOwner);
    }
}
