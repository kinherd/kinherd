// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.api.ApiResponse;
import dev.kinherd.app.direct.DirectIdentity;
import dev.kinherd.app.peer.Fingerprint;

import org.junit.After;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.ByteArrayOutputStream;
import java.io.InputStream;
import java.net.ServerSocket;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.security.cert.CertificateException;
import java.security.cert.X509Certificate;
import java.util.List;

import javax.net.ssl.HttpsURLConnection;
import javax.net.ssl.KeyManagerFactory;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLHandshakeException;
import javax.net.ssl.TrustManager;
import javax.net.ssl.X509TrustManager;

import fi.iki.elonen.NanoHTTPD;

/** The direct listener over real TLS with its generated EC certificate, and a client that trusts only the certificate's SHA-256. */
public class DirectTlsTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    GatewayServer server;

    @After public void tearDown() { if (server != null) server.stop(); }

    int start(DirectIdentity id) throws Exception {
        int port;
        try (ServerSocket s = new ServerSocket(0)) { port = s.getLocalPort(); }
        server = new GatewayServer("127.0.0.1", port, req -> "/livez".equals(req.path)
                ? ApiResponse.json(200, "{\"ok\":true}") : ApiResponse.json(404, "{\"error\":{\"code\":\"not_found\",\"message\":\"x\"}}"));
        KeyManagerFactory kmf = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
        kmf.init(id.keyStore, id.password);
        server.makeSecure(NanoHTTPD.makeSSLSocketFactory(id.keyStore, kmf), new String[]{"TLSv1.3", "TLSv1.2"});
        server.start(5_000, true);
        return port;
    }

    /** What the client library does: the leaf's SHA-256 must equal the pin; host names are not checked (the pin is the identity). */
    static HttpsURLConnection pinned(String url, String pin) throws Exception {
        X509TrustManager tm = new X509TrustManager() {
            @Override public void checkClientTrusted(X509Certificate[] c, String a) throws CertificateException { throw new CertificateException(); }
            @Override public void checkServerTrusted(X509Certificate[] c, String a) throws CertificateException {
                if (c == null || c.length == 0 || !Fingerprint.sha256Hex(c[0].getEncoded()).equals(pin)) throw new CertificateException("pin mismatch");
            }
            @Override public X509Certificate[] getAcceptedIssuers() { return new X509Certificate[0]; }
        };
        SSLContext ctx = SSLContext.getInstance("TLS");
        ctx.init(null, new TrustManager[]{tm}, null);
        HttpsURLConnection c = (HttpsURLConnection) new URL(url).openConnection();
        c.setSSLSocketFactory(ctx.getSocketFactory());
        c.setHostnameVerifier((h, s) -> true);
        c.setConnectTimeout(3_000);
        c.setReadTimeout(5_000);
        return c;
    }

    @Test public void handshakeWithThePinnedCertificate() throws Exception {
        DirectIdentity id = DirectIdentity.load(tmp.getRoot(), "pixel-7-pro", List.of("127.0.0.1"));
        int port = start(id);
        HttpsURLConnection c = pinned("https://127.0.0.1:" + port + "/livez", id.certSha256);
        assertEquals(200, c.getResponseCode());
        assertEquals(id.certSha256, Fingerprint.sha256Hex(c.getServerCertificates()[0].getEncoded()));
        try (InputStream in = c.getInputStream()) {
            ByteArrayOutputStream b = new ByteArrayOutputStream();
            in.transferTo(b);
            assertTrue(new String(b.toByteArray(), StandardCharsets.UTF_8).contains("\"ok\":true"));
        }
    }

    @Test public void answersAreNeverGzippedAndHaveAContentLength() throws Exception {
        // NanoHTTPD would gzip JSON for "Accept-Encoding: gzip" and leak the Deflater of every answer
        DirectIdentity id = DirectIdentity.load(tmp.getRoot(), "pixel-7-pro", List.of("127.0.0.1"));
        int port = start(id);
        HttpsURLConnection c = pinned("https://127.0.0.1:" + port + "/livez", id.certSha256);
        c.setRequestProperty("Accept-Encoding", "gzip");
        assertEquals(200, c.getResponseCode());
        assertNull(c.getHeaderField("Content-Encoding"));
        assertNull(c.getHeaderField("Transfer-Encoding"));
        assertEquals("{\"ok\":true}".length(), c.getContentLengthLong());
        try (InputStream in = c.getInputStream()) { in.transferTo(new ByteArrayOutputStream()); }
    }

    @Test public void anotherPinFailsTheHandshake() throws Exception {
        DirectIdentity id = DirectIdentity.load(tmp.getRoot(), "pixel-7-pro", List.of("127.0.0.1"));
        int port = start(id);
        try {
            pinned("https://127.0.0.1:" + port + "/livez", "00".repeat(32)).getResponseCode();
            fail("handshake should fail");
        } catch (SSLHandshakeException expected) {
        }
    }
}
