// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertThrows;

import dev.kinherd.app.pair.HubPin;

import org.junit.Test;

/** The raw strings are the ones HubLink, PairingClient, DeviceFlow and HubPin actually produce. */
public class ProblemsTest {
    @Test public void linkErrors() {
        assertEquals(Problems.Link.NONE, Problems.link(null));
        assertEquals(Problems.Link.TOKEN_REJECTED, Problems.link("hub rejected the node token (HTTP 401)"));
        assertEquals(Problems.Link.HUB_REFUSED, Problems.link("hub refused the connection (HTTP 502): Bad Gateway"));
        assertEquals(Problems.Link.UNREACHABLE, Problems.link("cannot connect: Unable to resolve host \"ai.example.com\""));
        assertEquals(Problems.Link.UNREACHABLE, Problems.link("failed to connect to /10.0.0.2 (port 443): Connection refused"));
        assertEquals(Problems.Link.TIMEOUT, Problems.link("timeout"));
        assertEquals(Problems.Link.TLS, Problems.link("cannot connect: Certificate pinning failure!"));
        assertEquals(Problems.Link.PROTOCOL, Problems.link("bad message from hub: not JSON"));
        assertEquals(Problems.Link.OTHER, Problems.link("closed 1001: going away"));
    }

    @Test public void aFailureWithoutAMessageIsStillAFailure() {
        assertEquals("disk full", Problems.reason(new java.io.IOException("disk full")));
        assertEquals("java.lang.IllegalStateException", Problems.reason(new IllegalStateException()));
    }

    /** Nothing is paired yet, so this must not ask for a reset. */
    @Test public void aHubThatGivesOutAnotherAddressIsNotAPairing() {
        String said = assertThrows(HubPin.RepointException.class,
                () -> HubPin.checkAnswer(null, "https://192.0.2.20:8443", "wss://hub.example.com/v1/nodes/connect")).getMessage();
        assertEquals(Problems.Pairing.HUB_ADDRESS, Problems.pairing("Pairing failed: " + said));
    }

    @Test public void pairingErrors() {
        assertEquals(Problems.Pairing.CODE_REJECTED,
                Problems.pairing("Pairing failed: the code is unknown, used or expired: create a new one on the hub (HTTP 403)"));
        assertEquals(Problems.Pairing.RATE_LIMITED, Problems.pairing("Pairing failed: too many attempts, wait a minute (HTTP 429)"));
        assertEquals(Problems.Pairing.UNREACHABLE, Problems.pairing("Pairing failed: cannot reach https://h: timeout"));
        assertEquals(Problems.Pairing.DENIED, Problems.pairing("Pairing failed: an admin denied this device on the hub"));
        assertEquals(Problems.Pairing.EXPIRED, Problems.pairing("the authorization expired before an admin approved it; start again"));
        assertEquals(Problems.Pairing.OTHER_HUB, Problems.pairing("this node is paired with https://a; it will not switch to https://b"));
        assertEquals(Problems.Pairing.INVALID_HUB, Problems.pairing("hub: must be an https:// URL"));
        assertEquals(Problems.Pairing.INVALID_CODE, Problems.pairing("code: 4–32 letters or digits"));
        assertEquals(Problems.Pairing.CANCELLED, Problems.pairing("pairing cancelled on screen"));
        assertEquals(Problems.Pairing.DECLINED, Problems.pairing("pairing with https://h declined on screen"));
        assertEquals(Problems.Pairing.OTHER, Problems.pairing("Pairing failed: hub answer has no nodeToken"));
    }
}
