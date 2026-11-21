// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.util.Arrays;

public class GatewayVerifierTest {
    static final String PIN = "ab".repeat(32);

    /** A genuine gateway by default; tests break one fact at a time. */
    static final class Facts implements GatewayVerifier.PackageFacts {
        boolean installed = true, sameSigner = true, granted = true;
        byte[] signer = GatewayVerifier.hex(PIN);
        String declaredBy = IpcTransport.PACKAGE;
        int protection = GatewayVerifier.PROTECTION_SIGNATURE;

        @Override public boolean installed() { return installed; }
        @Override public boolean hasSigningCertificateSha256(byte[] sha256) { return Arrays.equals(signer, sha256); }
        @Override public boolean sameSignerAsCaller() { return sameSigner; }
        @Override public String permissionDeclaringPackage() { return declaredBy; }
        @Override public int permissionBaseProtection() { return protection; }
        @Override public boolean permissionGranted() { return granted; }
    }

    @Test public void genuineGatewayPasses() {
        assertNull(GatewayVerifier.check(new Facts(), PIN));
        assertNull(GatewayVerifier.check(new Facts(), null));
    }

    @Test public void squatterWithWrongSignerIsRejected() {
        Facts f = new Facts();
        f.signer = GatewayVerifier.hex("cd".repeat(32));
        assertTrue(GatewayVerifier.check(f, PIN).contains("pinned certificate"));
        f.sameSigner = true;                                    // same-signer is irrelevant once a pin is set
        assertTrue(GatewayVerifier.check(f, PIN).contains("pinned certificate"));
    }

    @Test public void withoutPinTheGatewayMustShareOurSigner() {
        Facts f = new Facts();
        f.sameSigner = false;
        assertTrue(GatewayVerifier.check(f, null).contains("not signed with this app's key"));
        assertNull(GatewayVerifier.check(f, PIN));              // a pin replaces the same-signer rule
    }

    @Test public void anyOfSeveralPinsIsAccepted() {
        String release = "cd".repeat(32), debug = PIN;
        Facts f = new Facts();                                  // signed with the "debug" key
        assertNull(GatewayVerifier.checkAny(f, Arrays.asList(release, debug)));
        f.signer = GatewayVerifier.hex(release);                // the release-signed gateway
        assertNull(GatewayVerifier.checkAny(f, Arrays.asList(release, debug)));
        f.signer = GatewayVerifier.hex("ef".repeat(32));        // neither
        assertTrue(GatewayVerifier.checkAny(f, Arrays.asList(release, debug)).contains("pinned certificate"));
        f.sameSigner = false;                                   // empty list = same-signer rule
        assertTrue(GatewayVerifier.checkAny(f, java.util.Collections.<String>emptyList()).contains("not signed with this app's key"));
    }

    @Test public void permissionMustBeTheGatewaysSignaturePermission() {
        Facts f = new Facts();
        f.declaredBy = null;
        assertTrue(GatewayVerifier.check(f, PIN).contains("not declared"));
        f.declaredBy = "com.evil.squatter";
        assertTrue(GatewayVerifier.check(f, PIN).contains("declared by com.evil.squatter"));
        f.declaredBy = IpcTransport.PACKAGE;
        f.protection = 0;                                       // normal
        assertTrue(GatewayVerifier.check(f, PIN).contains("not signature-protected"));
        f.protection = GatewayVerifier.PROTECTION_SIGNATURE;
        f.granted = false;
        assertTrue(GatewayVerifier.check(f, PIN).contains("not granted"));
    }

    @Test public void notInstalledComesFirst() {
        Facts f = new Facts();
        f.installed = false;
        f.sameSigner = false;
        assertEquals("gateway app not installed", GatewayVerifier.check(f, null));
    }

    @Test public void pinsAreNormalised() {
        assertEquals(PIN, GatewayVerifier.normalizePin("AB:".repeat(31) + "AB"));
        for (String bad : new String[]{null, "", "ab", "zz".repeat(32)}) {
            try { GatewayVerifier.normalizePin(bad); fail(bad); } catch (IllegalArgumentException expected) {}
        }
    }
}
