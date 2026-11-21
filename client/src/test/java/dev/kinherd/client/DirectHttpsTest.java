// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.After;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileInputStream;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.security.KeyStore;
import java.util.concurrent.atomic.AtomicReference;

import javax.net.ssl.KeyManagerFactory;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLServerSocket;

/** DirectHttps over real TLS: a self-signed EC node certificate is trusted only through its SHA-256 pin. */
public class DirectHttpsTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    SSLServerSocket server;
    final AtomicReference<String> request = new AtomicReference<>();
    String pin;

    @After public void tearDown() throws Exception { if (server != null) server.close(); }

    int start() throws Exception {
        File p12 = new File(tmp.getRoot(), "node.p12");
        Process p = new ProcessBuilder(new File(System.getProperty("java.home"), "bin/keytool").getPath(), "-genkeypair", "-keyalg", "EC",
                "-groupname", "secp256r1", "-alias", "direct", "-dname", "CN=tv", "-ext", "san=ip:127.0.0.1", "-validity", "2",
                "-storetype", "PKCS12", "-keystore", p12.getPath(), "-storepass", "changeit", "-keypass", "changeit")
                .redirectErrorStream(true).start();
        p.getInputStream().readAllBytes();
        assertEquals(0, p.waitFor());
        KeyStore ks = KeyStore.getInstance("PKCS12");
        try (FileInputStream in = new FileInputStream(p12)) { ks.load(in, "changeit".toCharArray()); }
        pin = DirectHttps.sha256(ks.getCertificate("direct").getEncoded());
        KeyManagerFactory kmf = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
        kmf.init(ks, "changeit".toCharArray());
        SSLContext ctx = SSLContext.getInstance("TLS");
        ctx.init(kmf.getKeyManagers(), null, null);
        server = (SSLServerSocket) ctx.getServerSocketFactory().createServerSocket(0, 5, java.net.InetAddress.getByName("127.0.0.1"));
        Thread t = new Thread(() -> {
            while (!server.isClosed()) {
                try (Socket s = server.accept()) {
                    InputStream in = s.getInputStream();
                    ByteArrayOutputStream head = new ByteArrayOutputStream();
                    int b;
                    while ((b = in.read()) >= 0) {
                        head.write(b);
                        String h = head.toString(StandardCharsets.ISO_8859_1);
                        if (h.endsWith("\r\n\r\n")) break;
                    }
                    String h = head.toString(StandardCharsets.ISO_8859_1);
                    java.util.regex.Matcher m = java.util.regex.Pattern.compile("(?i)content-length: *(\\d+)").matcher(h);
                    int len = m.find() ? Integer.parseInt(m.group(1)) : 0;
                    in.readNBytes(len);
                    request.set(h);
                    byte[] body = "{\"model\":{\"id\":\"clip\",\"version\":\"1\"},\"output\":{\"embedding\":[0.6,0.8]},\"ms\":4,\"backend\":\"npu\",\"servedBy\":\"tv\"}"
                            .getBytes(StandardCharsets.UTF_8);
                    OutputStream out = s.getOutputStream();
                    out.write(("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " + body.length + "\r\nConnection: close\r\n\r\n")
                            .getBytes(StandardCharsets.ISO_8859_1));
                    out.write(body);
                    out.flush();
                } catch (Exception ignored) {
                }
            }
        });
        t.setDaemon(true);
        t.start();
        return server.getLocalPort();
    }

    @Test public void pinnedNodeAnswers() throws Exception {
        int port = start();
        Result r = new DirectHttps().run("https://127.0.0.1:" + port, pin, "T1", null, "clip", new byte[]{1, 2, 3}, 2_000, 5_000);
        assertEquals(Path.DIRECT, r.path());
        assertEquals("tv", r.servedBy());
        assertEquals("https://127.0.0.1:" + port, r.gateway());
        assertTrue(request.get(), request.get().startsWith("POST /v1/models/clip/run "));
        assertTrue(request.get(), request.get().contains("Authorization: Ticket T1"));
    }

    @Test public void anotherCertificateIsRefused() throws Exception {
        int port = start();
        try {
            new DirectHttps().run("https://127.0.0.1:" + port, "00".repeat(32), "T1", null, "clip", new byte[]{1}, 2_000, 5_000);
            fail("pin mismatch must fail");
        } catch (java.io.IOException expected) {
            assertTrue(String.valueOf(expected), expected instanceof javax.net.ssl.SSLException);
        }
        assertEquals(null, request.get());                   // the ticket never left the client
    }
}
