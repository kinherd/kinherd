// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.content.Context;
import android.content.ContextWrapper;
import android.content.SharedPreferences;

import dev.kinherd.app.config.ConfigEdits;
import dev.kinherd.app.config.ConfigException;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.pair.HubPin;
import dev.kinherd.app.pair.PairingPayload;
import dev.kinherd.app.pair.TokenVault;
import dev.kinherd.app.ui.Problems;

import org.json.JSONObject;
import org.junit.Before;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.io.IOException;
import java.lang.reflect.Proxy;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.SocketTimeoutException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/** A device with a hub is not paired again, not even with the same one, until the pairing is reset. */
public class PairingAgainTest {
    static final String TOKEN = "t".repeat(40), HUB = "https://hub.example.com", WS = "wss://hub.example.com/v1/nodes/connect";
    static final String PAIRED = "{\"role\":\"node\",\"hub\":{\"url\":\"" + WS + "\",\"transport\":\"websocket\"},\"_pairedWith\":\"home\"}";
    static final String BY_HAND = "{\"role\":\"node\",\"hub\":{\"url\":\"" + WS + "\",\"token\":\"" + TOKEN + "\"}}";
    /** One for all tests: the app keeps the vault of the first context it sees. */
    private static String pin;
    private static final SharedPreferences PREFS = (SharedPreferences) Proxy.newProxyInstance(PairingAgainTest.class.getClassLoader(),
            new Class<?>[]{SharedPreferences.class}, (self, m, a) -> m.getName().equals("getString") && a[0].equals("hubPin") ? pin : null);

    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    final TokenVault vault = new TokenVault.Memory();

    @Before public void setUp() { pin = null; }

    /** What the refusal says, or null when the device may pair. */
    String refused(String conf) throws Exception {
        try { NodePairing.checkUnpaired(vault, new JSONObject(conf)); return null; }
        catch (HubPin.RepointException e) { return e.getMessage(); }
    }

    void pairVault() {
        vault.put(TOKEN, new HubPin(HUB, WS, null).toJson());
    }

    static void saysWhatToDo(String said) {
        assertNotNull("not refused", said);
        assertTrue(said, said.startsWith("this device is paired with " + HUB + " already") && said.contains("Reset pairing"));
        assertFalse(said, said.contains(TOKEN));
        assertEquals(Problems.Pairing.OTHER_HUB, Problems.pairing("Pairing failed: " + said)); // "Reset pairing in Settings first"
    }

    @Test public void aPairedDeviceNamesItsHubAndAsksForAReset() throws Exception {
        pairVault();
        saysWhatToDo(refused(PAIRED));
        saysWhatToDo(refused("{}")); // the block was taken out by hand: still paired
    }

    @Test public void aHubBlockWrittenByHandIsAPairingToo() throws Exception {
        String said = refused(BY_HAND);
        saysWhatToDo(said);
        assertTrue(said, said.contains("gateway.conf"));
        assertTrue(refused("{\"hub\":{\"url\":\"?\",\"token\":\"" + TOKEN + "\"}}").startsWith("this device is paired with a hub already"));
    }

    /** A link that works, although the vault has no pin of its hub. */
    @Test public void aHubBlockWhoseKeyIsInTheVaultIsAPairingToo() throws Exception {
        vault.put(TOKEN, null);
        assertEquals(TOKEN, GatewayConfig.parse(PAIRED, "tv", vault.get(), vault.pin()).hubLink.token);
        String said = refused(PAIRED);
        saysWhatToDo(said);
        assertTrue(said, said.contains("gateway.conf"));
    }

    @Test public void aDeviceWithoutAHubPairs() throws Exception {
        for (String conf : new String[]{"{}", "{\"role\":\"hub\",\"port\":8443}", PAIRED}) // the last: the key store lost the key and the pin
            assertEquals(conf, null, refused(conf));
        vault.put(TOKEN, null); // an earlier version stopped between the key and the pin of a first pairing
        assertEquals(null, refused("{}"));
    }

    @Test public void aResetMakesRoomForTheNextPairing() throws Exception {
        pairVault();
        for (String conf : new String[]{PAIRED, BY_HAND}) {
            saysWhatToDo(refused(conf));
            vault.clear();
            assertEquals(conf, null, refused(ConfigEdits.resetPairing(conf, false)));
        }
    }

    final Context app = new ContextWrapper(null) {
        @Override public Context getApplicationContext() { return this; }
        @Override public File getExternalFilesDir(String type) { return tmp.getRoot(); }
        @Override public SharedPreferences getSharedPreferences(String name, int mode) { return PREFS; }
    };

    /** Pairs with {@code request} from every source over this gateway.conf, which has to stay as it is; what the refusal says. */
    String refusedByPair(String conf, JSONObject request) throws Exception {
        File f = NodePairing.confFile(app);
        Files.write(f.toPath(), conf.getBytes(StandardCharsets.UTF_8));
        String said = null;
        for (NodePairing.Source by : NodePairing.Source.values()) {
            try {
                NodePairing.pair(app, PairingPayload.parse(request.toString()), by);
                fail("paired again");
            } catch (Exception e) {
                assertTrue("not refused: " + e, e instanceof HubPin.RepointException);
                said = e.getMessage();
            }
        }
        assertEquals(conf, text(f));
        return said;
    }

    static JSONObject request(String hub) throws Exception { return new JSONObject().put("v", 1).put("hub", hub).put("code", "K7TQ3MZA"); }

    /** The whole way: no request to the hub, so the code stays good, and the file stays as it was. */
    @Test public void aRefusedPairingSpendsNoCodeAndKeepsTheFile() throws Exception {
        try (ServerSocket hub = new ServerSocket(0, 5, InetAddress.getByName("127.0.0.1"))) {
            String origin = "https://127.0.0.1:" + hub.getLocalPort();
            saysWhatToDo(refusedByPair("{\"name\": \"tv\", \"role\": \"node\",\n \"hub\": {\"url\": \"wss://hub.example.com\", \"token\": \"" + TOKEN + "\"}}\n", request(origin)));
            pin = new HubPin(origin, origin, null).toJson();
            String said = refusedByPair("{\"name\": \"tv\", \"role\": \"node\", \"hub\": {\"url\": \"" + origin + "\"}}\n", request(origin));
            assertTrue(said, said.startsWith("this device is paired with " + origin + " already"));
            hub.setSoTimeout(200);
            try { hub.accept().close(); fail("the hub was asked"); } catch (SocketTimeoutException expected) { }
        }
    }

    /** One answer for a paired device, whatever is wrong with the request or the file besides: only a reset helps. */
    @Test public void aPairedDeviceIsToldSoBeforeAnythingElse() throws Exception {
        pin = new HubPin(HUB, WS, "ab".repeat(32)).toJson();
        saysWhatToDo(refusedByPair(PAIRED, request(HUB)));
        saysWhatToDo(refusedByPair(PAIRED, request(HUB).put("hubCertSha256", "cd".repeat(32)))); // the hub has a new certificate
        saysWhatToDo(refusedByPair(PAIRED, request(HUB).put("hubCertSha256", "ab".repeat(32))));
        saysWhatToDo(refusedByPair(PAIRED, request("https://other.example")));
        saysWhatToDo(refusedByPair("{broken", request(HUB)));
    }

    @Test public void aPinThatCannotBeReadIsRefusedInItsOwnWords() throws Exception {
        pin = "{}";
        for (String conf : new String[]{PAIRED, BY_HAND}) {
            String said = refusedByPair(conf, request(HUB));
            assertTrue(said, said.contains("hub pin cannot be read") && said.contains("Reset pairing"));
        }
    }

    /** The app stops here: nothing after it runs. */
    private static final class Stopped extends Error {}

    /** {@link #vault}, but instead of keeping a pairing it ends with {@code why}. */
    TokenVault vaultThatEndsWith(Throwable why) {
        return (TokenVault) Proxy.newProxyInstance(PairingAgainTest.class.getClassLoader(), new Class<?>[]{TokenVault.class}, (self, m, a) -> {
            if (m.getName().equals("put")) throw why;
            return m.invoke(vault, a);
        });
    }

    /** Saves the pairing that the hub at {@code origin} answered with {@code token}. */
    static void save(TokenVault to, File conf, String origin, String cert, String token) throws Exception {
        String ws = origin.replace("https://", "wss://") + "/v1/nodes/connect";
        NodePairing.save(to, conf, now -> ConfigEdits.paired(now, ws, cert, "home", null, false, token, "tv").text,
                token, HubPin.pinAfter(null, origin, cert, false, ws));
    }

    static String text(File f) throws Exception { return new String(Files.readAllBytes(f.toPath()), StandardCharsets.UTF_8); }

    void notPaired() {
        assertNull(vault.get());
        assertNull(vault.pin());
    }

    /** Stopped between gateway.conf and the vault: no key, no link, and as free to pair as before, with any hub. */
    @Test public void aPairingThatStoppedHalfwayIsDoneAgainWithoutAReset() throws Exception {
        String cert = "ab".repeat(32), other = "https://other.example";
        for (String[] next : new String[][]{{HUB, cert}, {HUB, "cd".repeat(32)}, {other, null}}) {
            File f = tmp.newFile();
            Files.write(f.toPath(), "{\"name\":\"tv\"}".getBytes(StandardCharsets.UTF_8));
            vault.put("o".repeat(40), null); // the key of a pairing that an earlier version did not finish
            assertThrows(Stopped.class, () -> save(vaultThatEndsWith(new Stopped()), f, HUB, cert, TOKEN));
            notPaired();
            String half = text(f);
            assertTrue(half, new JSONObject(half).has("hub"));
            assertThrows(ConfigException.class, () -> GatewayConfig.parse(half, "tv", vault.get(), vault.pin()));
            assertNull(refused(half));

            String token = "n".repeat(40);
            save(vault, f, next[0], next[1], token);
            GatewayConfig c = GatewayConfig.parse(text(f), "tv", vault.get(), vault.pin());
            assertEquals(next[0], HubPin.origin(c.hubLink.url));
            assertEquals(next[1], c.hubLink.certSha256);
            assertEquals(token, c.hubLink.token);
            assertTrue(refused(text(f)).startsWith("this device is paired with " + next[0] + " already")); // complete: no hub any more
            vault.clear();
        }
    }

    /** Cancel interrupts the pairing, here while the hub answers. */
    @Test public void aPairingCancelledWhileTheHubAnswersIsNotSaved() throws Exception {
        File f = new File(tmp.getRoot(), "gateway.conf");
        Thread.currentThread().interrupt();
        try { assertThrows(InterruptedException.class, () -> save(vault, f, HUB, null, TOKEN)); }
        finally { Thread.interrupted(); } // not for the next test
        notPaired();
        assertFalse(f.exists());
    }

    @Test public void aFileThatCannotBeWrittenLeavesTheDeviceUnpaired() throws Exception {
        File f = new File(tmp.getRoot(), "missing/gateway.conf");
        assertThrows(IOException.class, () -> save(vault, f, HUB, null, TOKEN));
        notPaired();
        assertNull(refused("{}"));
    }

    @Test public void aVaultThatFailsLeavesTheFileAsItWas() throws Exception {
        TokenVault broken = vaultThatEndsWith(new IllegalStateException("cannot save the token"));
        File f = new File(tmp.getRoot(), "gateway.conf");
        assertThrows(IllegalStateException.class, () -> save(broken, f, HUB, null, TOKEN));
        assertFalse(f.exists());
        String alone = "{\"role\": \"hub\", \"port\": 8443}\n";
        Files.write(f.toPath(), alone.getBytes(StandardCharsets.UTF_8));
        assertThrows(IllegalStateException.class, () -> save(broken, f, HUB, null, TOKEN));
        assertEquals(alone, text(f));
        notPaired();
    }
}
