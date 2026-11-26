// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.chat.ChatPackageTest;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.net.ConnectException;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** With "chatEngine" off (the default) chat packages are set aside, nothing loads and no endpoint listens. */
public class ChatSwitchTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    @Test public void offByDefault() throws Exception {
        JSONObject conf = new JSONObject().put("keystore_password", "pw").put("tokens", new JSONObject().put("t".repeat(32), "mac"))
                .put("chatEndpointPort", 18089);
        GatewayConfig cfg = GatewayConfig.parse(conf.toString(), "Pixel");
        Map<String, ModelPackage> pkgs = new LinkedHashMap<>();
        pkgs.put("gemma-4-e4b-it", new ModelPackage(ModelManifest.parse(ChatPackageTest.chat().toString()), new File("/x"), null));
        pkgs.put("clip", dev.kinherd.app.api.GatewayApiTest.pkg("clip", true));
        List<String> notes = new ArrayList<>();
        assertNull(GatewayCore.chatModels(cfg, pkgs, tmp.getRoot(), new GatewayLog(tmp.newFolder("log")), notes));
        assertEquals("image models stay with the scheduler, the chat package is set aside", List.of("clip"), new ArrayList<>(pkgs.keySet()));
        assertTrue(notes.toString(), notes.contains("chat model gemma-4-e4b-it not loaded: \"chatEngine\" is off"));
        assertTrue("no token file", !new File(tmp.getRoot(), "chat-endpoint.token").exists());
        // on, but no chat package: still nothing
        GatewayConfig on = GatewayConfig.parse(conf.put("chatEngine", true).toString(), "Pixel");
        List<String> n2 = new ArrayList<>();
        assertNull(GatewayCore.chatModels(on, pkgs, tmp.getRoot(), new GatewayLog(tmp.newFolder("log2")), n2));
        assertTrue(n2.toString(), n2.contains("\"chatEngine\" is on, but no chat package is installed"));
        try (Socket s = new Socket()) {
            s.connect(new InetSocketAddress("127.0.0.1", 18089), 500);
            throw new AssertionError("something listens on the chat endpoint port");
        } catch (ConnectException expected) {
            // nothing bound
        }
    }
}
