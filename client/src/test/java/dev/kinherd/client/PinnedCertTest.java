// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Test;

import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.security.cert.CertificateException;
import java.security.cert.X509Certificate;

public class PinnedCertTest {
    static String pem(String name) throws Exception {
        try (InputStream in = PinnedCertTest.class.getResourceAsStream("/" + name)) { return new String(in.readAllBytes(), StandardCharsets.US_ASCII); }
    }

    @Test public void matchesOnlySanEntries() throws Exception {
        PinnedCert a = new PinnedCert(pem("test-gateway-a.pem")); // SAN: IP 192.168.100.2, DNS gw-a.local
        assertTrue(a.matchesHost("192.168.100.2"));
        assertTrue(a.matchesHost("GW-A.local"));
        assertFalse(a.matchesHost("192.168.100.3"));
        assertFalse(a.matchesHost("test-gateway-a")); // the CN is not a SAN
        assertFalse(a.matchesHost("gw-b.local"));
        assertFalse(a.matchesHost(""));
        assertFalse(a.matchesHost("::1"));
    }

    @Test public void trustsOnlyThePinnedCertificate() throws Exception {
        PinnedCert a = new PinnedCert(pem("test-gateway-a.pem")), b = new PinnedCert(pem("test-gateway-b.pem"));
        a.trustManager().checkServerTrusted(new X509Certificate[]{a.cert}, "ECDHE_ECDSA");
        try { a.trustManager().checkServerTrusted(new X509Certificate[]{b.cert}, "ECDHE_ECDSA"); fail(); }
        catch (CertificateException expected) {}
        try { a.trustManager().checkServerTrusted(new X509Certificate[0], "ECDHE_ECDSA"); fail(); }
        catch (CertificateException expected) {}
    }

    @Test public void rejectsNonCertificates() {
        try { new PinnedCert("hello"); fail(); } catch (CertificateException expected) {}
    }

    @Test public void transportValidatesItsConfiguration() throws Exception {
        String a = pem("test-gateway-a.pem"), tok = "t".repeat(32);
        new HttpsTransport("https://192.168.100.2:8443/", tok, a, 1000, 1000);
        for (String[] bad : new String[][]{{"http://192.168.100.2:8443", tok}, {"https://192.168.100.9:8443", tok}, {"https://192.168.100.2:8443", "short"}}) {
            try { new HttpsTransport(bad[0], bad[1], a, 1000, 1000); fail(bad[0]); } catch (IllegalArgumentException expected) {}
        }
    }
}
