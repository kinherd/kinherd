// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.direct.DirectIdentity;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.NodeProtocol;
import dev.kinherd.app.pair.HubPin;
import dev.kinherd.app.pair.TokenVault;

import org.json.JSONObject;
import org.junit.After;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.BufferedReader;
import java.io.File;
import java.io.IOException;
import java.io.InputStreamReader;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

import javax.net.ssl.KeyManagerFactory;
import javax.net.ssl.SSLContext;

/** A pairing reset: forgotten on the device first, whatever the hub says, then reported to the pinned hub only. */
public class HubUnpairTest {
    static final String TOKEN = "t".repeat(40), ASKED = "POST /v1/nodes/unpair +token, paired here: false";
    static final long PATIENT = 10_000;
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    final TokenVault vault = new TokenVault.Memory();

    /** A stand-in hub address over TLS; one connection per request. */
    final class Hub {
        final List<String> requests = Collections.synchronizedList(new ArrayList<>());
        final ServerSocket server;
        final String certSha256;
        volatile int code = 200;
        volatile String header = "";
        /** Reads the request and never answers. */
        volatile boolean silent;

        Hub(String name) throws Exception {
            DirectIdentity id = DirectIdentity.load(tmp.newFolder(name), name, List.of("127.0.0.1"));
            KeyManagerFactory keys = KeyManagerFactory.getInstance(KeyManagerFactory.getDefaultAlgorithm());
            keys.init(id.keyStore, id.password);
            SSLContext tls = SSLContext.getInstance("TLS");
            tls.init(keys.getKeyManagers(), null, null);
            certSha256 = id.certSha256;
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
                    for (String l; (l = in.readLine()) != null && !l.isEmpty(); ) if (l.equals("Authorization: Bearer " + TOKEN)) auth = " +token";
                    requests.add(first.substring(0, first.lastIndexOf(' ')) + auth + ", paired here: " + (vault.get() != null || vault.pin() != null));
                    if (silent) in.read(); // until the client gives up
                    else s.getOutputStream().write(("HTTP/1.1 " + code + " x\r\n" + header + "Connection: close\r\nContent-Length: 0\r\n\r\n").getBytes(StandardCharsets.US_ASCII));
                } catch (IOException | RuntimeException ignored) { } // closed, or a client that refused the certificate
            }
        }

        String origin() { return "https://127.0.0.1:" + server.getLocalPort(); }
        void stop() { try { server.close(); } catch (IOException ignored) {} }
    }

    Hub hub, home;
    File lan;
    String conf = "";

    @Before public void setUp() throws Exception {
        hub = new Hub("hub");
        home = new Hub("home");
        lan = new File(tmp.getRoot(), "hub-lan.json");
        pair(hub.certSha256);
    }

    @After public void tearDown() { hub.stop(); home.stop(); }

    void pair(String cert) {
        vault.put(TOKEN);
        vault.setPin(new HubPin(hub.origin(), hub.origin(), cert).toJson());
    }

    /** Saves {@code home} as the LAN address of the hub at {@code of}. */
    void saveLan(String of) throws Exception {
        String url = HubEndpoint.of(home.origin(), TOKEN, null).url;
        JSONObject saved = new JSONObject().put("hub", HubEndpoint.of(of, TOKEN, null).url)
                .put("lan", NodeProtocol.lanJson(List.of(new NodeProtocol.LanEndpoint(url, home.certSha256))));
        Files.write(lan.toPath(), saved.toString().getBytes(StandardCharsets.UTF_8));
    }

    HubUnpair forget() {
        HubUnpair old = HubUnpair.forget(vault, lan, conf);
        assertNull(vault.get());
        assertNull(vault.pin());
        return old;
    }

    void answers(HubUnpair.Result want, long timeoutMs) {
        HubUnpair.Answer a = forget().ask(timeoutMs);
        assertEquals(a.why, want, a.result);
        assertEquals(want == HubUnpair.Result.UNCONFIRMED, a.why != null);
        assertFalse(a.why, a.why != null && a.why.contains(TOKEN));
    }

    @Test public void theHubRemovesTheKey() {
        answers(HubUnpair.Result.REMOVED, PATIENT);
        assertEquals(List.of(ASKED), hub.requests);
    }

    @Test public void theHubNoLongerKnowsTheKey() throws Exception {
        saveLan(hub.origin());
        hub.code = 401;
        answers(HubUnpair.Result.REFUSED, PATIENT);
        assertEquals(List.of(ASKED), hub.requests);
        assertEquals(List.of(), home.requests);
    }

    @Test public void anAnswerThatIsNoRemovalIsUnconfirmed() {
        for (int code : new int[]{404, 403, 500, 204}) {
            pair(hub.certSha256);
            hub.code = code;
            HubUnpair.Answer a = forget().ask(PATIENT);
            assertEquals(HubUnpair.Result.UNCONFIRMED, a.result);
            assertEquals("it answered " + code, a.why);
        }
        assertEquals(Collections.nCopies(4, ASKED), hub.requests);
    }

    @Test public void noAnswer() {
        hub.stop();
        answers(HubUnpair.Result.UNCONFIRMED, PATIENT);
    }

    @Test public void aHubThatIsTooSlowIsNotWaitedFor() {
        hub.silent = true;
        long t0 = System.nanoTime();
        answers(HubUnpair.Result.UNCONFIRMED, 1_500);
        long ms = (System.nanoTime() - t0) / 1_000_000;
        assertTrue(ms + " ms", ms >= 1_000 && ms < 8_000);
        assertEquals(List.of(ASKED), hub.requests);
    }

    @Test public void theLanAddressOfTheSameHubIsAskedWhenItsOwnFails() throws Exception {
        saveLan(hub.origin());
        hub.code = 502;
        answers(HubUnpair.Result.REMOVED, PATIENT);
        assertEquals(List.of(ASKED), hub.requests);
        assertEquals(List.of(ASKED), home.requests);
    }

    @Test public void noOtherHubIsAsked() throws Exception {
        saveLan("https://another.example"); // the list of a hub this device was paired with before
        hub.code = 302;
        hub.header = "Location: " + home.origin() + "/v1/nodes/unpair\r\n";
        answers(HubUnpair.Result.UNCONFIRMED, PATIENT);
        assertEquals(List.of(ASKED), hub.requests);
        assertEquals(List.of(), home.requests);
    }

    @Test public void anotherCertificateGetsNoToken() {
        pair(home.certSha256);
        answers(HubUnpair.Result.UNCONFIRMED, PATIENT);
        assertEquals(List.of(), hub.requests);
    }

    @Test public void aPairingThatCannotBeReadIsForgottenToo() {
        vault.setPin("{not json");
        answers(HubUnpair.Result.UNCONFIRMED, PATIENT);
        pair(hub.certSha256);
        vault.put(null);
        answers(HubUnpair.Result.UNCONFIRMED, PATIENT);
        assertEquals(List.of(), hub.requests);
    }

    @Test public void withoutAPairingThereIsNothingToAsk() {
        vault.clear();
        assertNull(HubUnpair.forget(vault, lan, ""));
        assertNull(HubUnpair.forget(vault, lan, "{\"role\": \"node\", \"hub\": {\"url\": \"wss://hub.example\"}}"));
        assertNull(HubUnpair.forget(vault, lan, "{not json"));
    }

    @Test public void aKeyWrittenIntoTheFileIsLeftForThePersonToRemove() {
        for (String transport : new String[]{"websocket", "https"}) {
            conf = "{\"role\": \"node\", \"hub\": {\"url\": \"" + home.origin() + "\", \"transport\": \"" + transport + "\", \"token\": \"" + "w".repeat(40) + "\"}}";
            vault.clear();
            HubUnpair.Answer a = forget().ask(PATIENT);
            assertEquals(HubUnpair.Result.UNCONFIRMED, a.result);
            assertFalse(a.why, a.why.contains("www"));
        }
        assertEquals(List.of(), hub.requests);
        pair(hub.certSha256); // next to a pairing: that key is removed, the other one is still left
        answers(HubUnpair.Result.UNCONFIRMED, PATIENT);
        assertEquals(List.of(ASKED), hub.requests);
        assertEquals(List.of(), home.requests);
    }

    @Test public void thePairedKeyWrittenIntoTheFileTooIsOneKey() {
        conf = "{\"hub\": {\"token\": \"" + TOKEN + "\"}}";
        answers(HubUnpair.Result.REMOVED, PATIENT);
    }
}
