// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.content.Context;
import android.content.ContextWrapper;
import android.content.SharedPreferences;

import dev.kinherd.app.config.ConfigEdits;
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
        vault.put(TOKEN);
        vault.setPin(new HubPin(HUB, WS, null).toJson());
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

    @Test public void aDeviceWithoutAHubPairs() throws Exception {
        for (String conf : new String[]{"{}", "{\"role\":\"hub\",\"port\":8443}", PAIRED}) // the last: the key store lost the key and the pin
            assertEquals(conf, null, refused(conf));
        vault.put(TOKEN); // stopped between the key and the pin of a first pairing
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

    /** The whole way: no request to the hub, so the code stays good, and the file stays as it was. */
    @Test public void aRefusedPairingSpendsNoCodeAndKeepsTheFile() throws Exception {
        Context app = new ContextWrapper(null) {
            @Override public Context getApplicationContext() { return this; }
            @Override public File getExternalFilesDir(String type) { return tmp.getRoot(); }
            @Override public SharedPreferences getSharedPreferences(String name, int mode) { return PREFS; }
        };
        File conf = NodePairing.confFile(app);
        try (ServerSocket hub = new ServerSocket(0, 5, InetAddress.getByName("127.0.0.1"))) {
            String origin = "https://127.0.0.1:" + hub.getLocalPort();
            String byHand = "{\"name\": \"tv\", \"role\": \"node\",\n \"hub\": {\"url\": \"wss://hub.example.com\", \"token\": \"" + TOKEN + "\"}}\n";
            String paired = "{\"name\": \"tv\", \"role\": \"node\", \"hub\": {\"url\": \"" + origin + "\"}}\n";
            for (String text : new String[]{byHand, paired}) {
                pin = text.equals(paired) ? new HubPin(origin, origin, null).toJson() : null;
                Files.write(conf.toPath(), text.getBytes(StandardCharsets.UTF_8));
                for (NodePairing.Source by : NodePairing.Source.values()) {
                    try {
                        NodePairing.pair(app, PairingPayload.parse("{\"v\":1,\"hub\":\"" + origin + "\",\"code\":\"K7TQ3MZA\"}"), by);
                        fail("paired again");
                    } catch (Exception e) {
                        assertTrue("not refused: " + e, e instanceof HubPin.RepointException && e.getMessage().startsWith("this device is paired with " + (pin == null ? HUB : origin) + " already"));
                    }
                }
                assertEquals(text, new String(Files.readAllBytes(conf.toPath()), StandardCharsets.UTF_8));
            }
            hub.setSoTimeout(200);
            try { hub.accept().close(); fail("the hub was asked"); } catch (SocketTimeoutException expected) { }
        }
    }
}
