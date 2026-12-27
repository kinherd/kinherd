// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.peer.Fingerprint;

import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.util.ArrayList;
import java.util.Collection;
import java.util.List;

/** The direct listener's self-signed EC certificate: valid X.509, CN + IP SANs, kept while they match, re-made when not. */
public class DirectIdentityTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    @Test public void certificateIsValidAndSelfSigned() throws Exception {
        File dir = new File(tmp.getRoot(), "direct");
        DirectIdentity id = DirectIdentity.load(dir, "Living Room TV, 2nd", List.of("192.168.100.2"));
        assertTrue(id.created);
        id.cert.checkValidity();
        id.cert.verify(id.cert.getPublicKey());                     // self-signed, signature verifies
        assertEquals("EC", id.cert.getPublicKey().getAlgorithm());
        assertEquals("SHA256withECDSA", id.cert.getSigAlgName());
        assertEquals(3, id.cert.getVersion());
        assertTrue(id.cert.getSubjectX500Principal().getName().startsWith("CN=Living Room TV"));
        assertEquals(id.cert.getSubjectX500Principal(), id.cert.getIssuerX500Principal());
        List<String> ips = new ArrayList<>();
        Collection<List<?>> sans = id.cert.getSubjectAlternativeNames();
        for (List<?> s : sans) if ((Integer) s.get(0) == 7) ips.add((String) s.get(1));
        assertEquals(List.of("192.168.100.2"), ips);
        assertTrue(id.cert.getExtendedKeyUsage().contains("1.3.6.1.5.5.7.3.1"));
        assertEquals(Fingerprint.sha256Hex(id.cert.getEncoded()), id.certSha256);
        assertEquals(64, id.certSha256.length());
        assertTrue(new File(dir, "direct.p12").isFile());
    }

    @Test public void keptWhileTheAddressIsTheSameRemadeWhenItChanges() throws Exception {
        File dir = tmp.getRoot();
        DirectIdentity a = DirectIdentity.load(dir, "tv", List.of("192.168.100.2"));
        DirectIdentity b = DirectIdentity.load(dir, "tv", List.of("192.168.100.2"));
        assertFalse(b.created);
        assertEquals(a.certSha256, b.certSha256);
        DirectIdentity c = DirectIdentity.load(dir, "tv", List.of("10.0.0.5"));
        assertTrue(c.created);
        assertNotEquals(a.certSha256, c.certSha256);
        DirectIdentity d = DirectIdentity.load(dir, "renamed", List.of("10.0.0.5"));
        assertTrue(d.created);
        DirectIdentity two = DirectIdentity.load(dir, "renamed", List.of("10.0.0.5", "192.168.1.9"));
        assertTrue(two.created);
        assertFalse(DirectIdentity.load(dir, "renamed", List.of("192.168.1.9", "10.0.0.5")).created);
    }

    @Test public void aDamagedStoreIsReplaced() throws Exception {
        File dir = tmp.getRoot();
        DirectIdentity.load(dir, "tv", List.of("192.168.100.2"));
        java.nio.file.Files.write(new File(dir, "direct.p12").toPath(), new byte[]{1, 2, 3});
        assertTrue(DirectIdentity.load(dir, "tv", List.of("192.168.100.2")).created);
    }

    @Test public void advertisement() throws Exception {
        DirectNode n = new DirectNode(9443, new TicketVerifier(() -> 0L, () -> "tv"), new DirectUsage(null, () -> 0L));
        assertEquals(0, n.advert().length());                       // {} withdraws an earlier advertisement
        n.serving("192.168.100.2", 24, "ab".repeat(32));
        JSONObject a = n.advert();
        assertEquals("https://192.168.100.2:9443", a.getJSONArray("endpoints").getString(0));
        assertEquals("ab".repeat(32), a.getString("certSha256"));
        assertEquals("192.168.100.0/24", a.getJSONArray("subnets").getString(0));
        n.serving("10.1.2.3", 8, "ab".repeat(32));
        assertEquals("10.1.0.0/16", n.advert().getJSONArray("subnets").getString(0)); // the hub takes /16 or longer
        assertEquals("172.16.0.0/12", DirectNode.subnet("172.20.1.1", 12));
        n.stopped(null);
        assertEquals(0, n.advert().length());
    }
}
