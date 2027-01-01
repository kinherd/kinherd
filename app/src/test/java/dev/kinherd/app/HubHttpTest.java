// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.direct.DirectIdentity;
import dev.kinherd.app.net.HttpBodies;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.NodeProtocol;

import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.BufferedReader;
import java.io.IOException;
import java.io.InputStreamReader;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

import javax.net.ssl.KeyManagerFactory;
import javax.net.ssl.SSLContext;

import okhttp3.Response;

/** Which of the hub's addresses a request goes to, over real TLS with a pinned certificate per address. */
public class HubHttpTest {
    static final String TOKEN = "t".repeat(40);
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    /** One hub address: answers every request with {@code code} and {@code body}, one connection each. */
    final class Address {
        final List<String> requests = Collections.synchronizedList(new ArrayList<>()); // "GET /path" + " +token" when it came along
        final List<String> last = Collections.synchronizedList(new ArrayList<>()); // the range and encoding headers
        final ServerSocket server;
        final String certSha256;
        volatile int code = 200, announce = -1; // announce: Content-Length, when it is not the body's
        volatile String body = "";

        Address(String name) throws Exception {
            DirectIdentity id = DirectIdentity.load(tmp.newFolder(name), name, List.of("127.0.0.1"));
            KeyManagerFactory keys = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
            keys.init(id.keyStore, id.password);
            SSLContext tls = SSLContext.getInstance("TLS");
            tls.init(keys.getKeyManagers(), null, null);
            certSha256 = id.certSha256;
            body = name;
            server = tls.getServerSocketFactory().createServerSocket(0, 5, InetAddress.getByName("127.0.0.1"));
            Thread t = new Thread(this::serve, name);
            t.setDaemon(true);
            t.start();
        }

        private void serve() {
            while (!server.isClosed()) {
                try (Socket s = server.accept()) {
                    BufferedReader in = new BufferedReader(new InputStreamReader(s.getInputStream(), StandardCharsets.US_ASCII));
                    String first = in.readLine(), auth = "";
                    for (String l; (l = in.readLine()) != null && !l.isEmpty(); )
                        if (l.equals("Authorization: Bearer " + TOKEN)) auth = " +token";
                        else if (l.contains("Range: ") || l.contains("Accept-Encoding: ")) last.add(l);
                    requests.add(first.substring(0, first.lastIndexOf(' ')) + auth);
                    s.getOutputStream().write(("HTTP/1.1 " + code + " x\r\nConnection: close\r\nContent-Length: "
                            + (announce < 0 ? body.length() : announce) + "\r\n\r\n" + body).getBytes(StandardCharsets.US_ASCII));
                } catch (IOException | RuntimeException ignored) { } // closed, or a client that refused the certificate
            }
        }

        HubEndpoint endpoint(String pin) { return HubEndpoint.of("wss://127.0.0.1:" + server.getLocalPort(), TOKEN, pin); }
        NodeProtocol.LanEndpoint lan() { return new NodeProtocol.LanEndpoint(endpoint(certSha256).url, certSha256); }
        void stop() { try { server.close(); } catch (IOException ignored) {} }
    }

    Address home, attic, online;
    HubEndpoint active;
    final List<NodeProtocol.LanEndpoint> lan = new ArrayList<>();

    @Before public void setUp() throws Exception {
        home = new Address("home");
        attic = new Address("attic");
        online = new Address("online");
        active = home.endpoint(home.certSha256);
        lan.add(attic.lan());
        lan.add(home.lan());
    }

    @After public void tearDown() { home.stop(); attic.stop(); online.stop(); }

    HubHttp http() { return new HubHttp(online.endpoint(online.certSha256), () -> active, () -> lan); }

    @Test public void asksTheAddressTheLinkIsOnThenTheSavedOnesThenThePublicOne() throws Exception {
        HubHttp h = http();
        assertEquals("home", h.get("/v1/recipes/match").body);
        home.stop();
        assertEquals("attic", h.get("/v1/recipes/match").body);
        attic.stop();
        assertEquals("online", h.get("/v1/recipes/match").body);
        assertEquals(List.of("GET /v1/recipes/match +token"), home.requests);
        assertEquals(List.of("GET /v1/recipes/match +token"), attic.requests);
        assertEquals(List.of("GET /v1/recipes/match +token"), online.requests);
        online.stop();
        try { h.get("/v1/recipes/match"); fail(); } catch (IOException expected) { }
    }

    @Test public void aRefusalFromTheLanIsTheAnswerOnlyWhenNoOtherAddressAnswers() throws Exception {
        home.code = attic.code = 404;
        assertEquals("online", http().get("/v1/revocations").body);
        online.code = 403;
        assertEquals(403, http().get("/v1/revocations").code);
        online.stop();
        assertEquals(404, http().get("/v1/revocations").code);
    }

    @Test public void aDownloadGoesOnWhereItStopped() throws Exception {
        try (Response r = http().open("/v1/packages/m/1/model.gguf", 900, "ab")) { assertEquals(200, r.code()); }
        assertEquals(java.util.Set.of("Range: bytes=900-", "If-Range: \"ab\"", "Accept-Encoding: identity"), new java.util.HashSet<>(home.last));
        home.last.clear();
        try (Response r = http().open("/v1/packages/m/1/model.gguf", 0, null)) { assertEquals(200, r.code()); }
        assertEquals(List.of("Accept-Encoding: identity"), home.last);
    }

    @Test public void anAddressWithAnotherCertificateGetsNoToken() throws Exception {
        active = home.endpoint(online.certSha256);
        lan.clear();
        assertEquals("online", http().get("/v1/recipes/match").body);
        assertTrue(home.requests.toString(), home.requests.isEmpty());
    }

    @Test public void updatesCarryNoTokenAndACutBodyGoesToTheNextAddress() throws Exception {
        home.announce = 1000; // closes after 4 bytes
        String got = http().getPublic("/updates/manifest.json?channel=stable", r -> {
            try (Response x = r) { return HttpBodies.utf8(x.body(), 2000); }
        });
        assertEquals("attic", got);
        assertEquals(List.of("GET /updates/manifest.json?channel=stable"), home.requests);
        assertEquals(List.of("GET /updates/manifest.json?channel=stable"), attic.requests);
    }
}
