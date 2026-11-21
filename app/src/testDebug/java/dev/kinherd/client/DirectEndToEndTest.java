// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.fail;

import android.graphics.Bitmap;

import dev.kinherd.app.DirectTestServer;
import dev.kinherd.app.direct.DirectIdentity;
import dev.kinherd.app.direct.TicketVerifierTest;

import org.junit.After;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.util.List;

/**
 * The real client path (DirectHttps) against the real node listener (GatewayServer + GatewayApi.handleDirect over
 * TLS with the node's generated certificate), with a photo-sized body: a good ticket runs, a refused one must come
 * back as the node's 401 answer (not a connection reset).
 */
public class DirectEndToEndTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    DirectTestServer node;

    @After public void tearDown() { if (node != null) node.stop(); }

    @Test public void ticketedRunAndRefusalOverTls() throws Exception {
        DirectIdentity id = DirectIdentity.load(tmp.getRoot(), "pixel-7-pro", List.of("127.0.0.1"));
        node = DirectTestServer.start(id);
        byte[] photo = new byte[300 * 1024];
        String url = "https://127.0.0.1:" + node.port;
        Result r = new DirectHttps().run(url, id.certSha256, node.ticket("pixel-7-pro", "clip", "7"), null, "clip", photo, 2_000, 10_000);
        assertEquals(Path.DIRECT, r.path());
        assertEquals("pixel-7-pro", r.servedBy());
        for (int i = 0; i < 3; i++) {
            try {
                new DirectHttps().run(url, id.certSha256, node.ticket("tv", "clip", "7"), null, "clip", photo, 2_000, 10_000);
                fail("a ticket for another node must be refused");
            } catch (GatewayException e) {
                // The JDK's HttpURLConnection drops a 401 body in streaming mode (HttpRetryException); Android's keeps it.
                // What matters here: a 401, not a connection reset (rawRefusalIsAnsweredNotReset checks the body).
                assertEquals(e.getMessage(), 401, e.status);
            }
        }
        // and the listener still serves afterwards
        assertEquals(Path.DIRECT, new DirectHttps().run(url, id.certSha256, node.ticket("pixel-7-pro", "clip", "7"), null, "clip", photo, 2_000, 10_000).path());
    }

    /**
     * Regression (on-device "Connection reset"): the node refused a run before reading its body and closed the socket,
     * so TCP reset the connection while the client was still uploading the photo, hiding the node's answer. The server
     * now reads the rest of the declared body first: the upload completes and the client reads the 401.
     */
    @Test public void rawRefusalIsAnsweredNotReset() throws Exception {
        DirectIdentity id = DirectIdentity.load(tmp.getRoot(), "pixel-7-pro", List.of("127.0.0.1"));
        node = DirectTestServer.start(id);
        for (String auth : new String[]{"Ticket " + node.ticket("tv", "clip", "7"), "Bearer " + "a".repeat(40)}) {
            try (javax.net.ssl.SSLSocket s = (javax.net.ssl.SSLSocket) DirectHttps.socketFactory(id.certSha256).createSocket("127.0.0.1", node.port)) {
                s.setSoTimeout(10_000);
                byte[] body = new byte[2 * 1024 * 1024];
                java.io.OutputStream o = s.getOutputStream();
                o.write(("POST /v1/models/clip/run HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: " + auth
                        + "\r\nContent-Type: image/jpeg\r\nContent-Length: " + body.length + "\r\n\r\n").getBytes(java.nio.charset.StandardCharsets.US_ASCII));
                o.write(body);                                  // used to fail: Broken pipe / Connection reset
                o.flush();
                String answer = new String(s.getInputStream().readAllBytes(), java.nio.charset.StandardCharsets.UTF_8);
                org.junit.Assert.assertTrue(answer, answer.startsWith("HTTP/1.1 401"));
                org.junit.Assert.assertTrue(answer, answer.contains("\"invalid_ticket\""));
            }
        }
    }

    /** Keep-alive: repeated runs on one node reuse one pooled TLS connection (no new TCP + TLS handshake per call). */
    @Test public void connectionsAreReused() throws Exception {
        DirectIdentity id = DirectIdentity.load(tmp.getRoot(), "pixel-7-pro", List.of("127.0.0.1"));
        node = DirectTestServer.start(id);
        String url = "https://127.0.0.1:" + node.port;
        byte[] photo = new byte[50 * 1024];
        String uses = node.ticket("pixel-7-pro", "clip", "7", 10);
        int before = DirectHttps.socketsOpened.get();
        for (int i = 0; i < 5; i++)
            assertEquals(Path.DIRECT, new DirectHttps().run(url, id.certSha256, uses, null, "clip", photo, 2_000, 10_000).path());
        assertEquals(1, DirectHttps.socketsOpened.get() - before);
    }
}
