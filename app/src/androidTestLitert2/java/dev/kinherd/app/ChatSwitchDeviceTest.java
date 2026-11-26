// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.fail;

import android.content.Context;

import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import dev.kinherd.app.chat.ChatModels;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.ModelPackage;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;
import org.junit.runner.RunWith;

import java.io.File;
import java.net.ConnectException;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/** The core's switch on the phone build: off = no chat runtime and nothing on the port; on = the endpoint listens. */
@RunWith(AndroidJUnit4.class)
public class ChatSwitchDeviceTest {
    static final int PORT = 18090;

    static boolean listening() throws Exception {
        try (Socket s = new Socket()) { s.connect(new InetSocketAddress("127.0.0.1", PORT), 500); return true; }
        catch (ConnectException e) { return false; }
    }

    @Test public void offByDefaultOnWithTheSwitch() throws Exception {
        Context app = InstrumentationRegistry.getInstrumentation().getTargetContext();
        File dir = new File(app.getCacheDir(), "switch-test");
        dir.mkdirs();
        JSONObject conf = new JSONObject().put("keystore_password", "pw").put("tokens", new JSONObject().put("t".repeat(32), "mac"))
                .put("chatEndpointPort", PORT);
        JSONObject mf = new JSONObject().put("schema", 1).put("id", "c").put("version", "1").put("task", "chat").put("file", "c.gguf")
                .put("sha256", "0".repeat(64)).put("runtime", "llama.cpp").put("accelerators", new JSONArray().put("cpu")).put("memoryMB", 1);
        Map<String, ModelPackage> pkgs = new LinkedHashMap<>();
        pkgs.put("c", new ModelPackage(ModelManifest.parse(mf.toString()), dir, null));
        List<String> notes = new ArrayList<>();
        assertNull(GatewayCore.chatModels(GatewayConfig.parse(conf.toString(), "Pixel"), new LinkedHashMap<>(pkgs), dir, new GatewayLog(dir), notes));
        if (listening()) fail("the endpoint listens with the switch off");
        ChatModels on = GatewayCore.chatModels(GatewayConfig.parse(conf.put("chatEngine", true).toString(), "Pixel"), new LinkedHashMap<>(pkgs), dir,
                new GatewayLog(dir), notes);
        assertNotNull(on);
        try {
            if (!listening()) fail("the endpoint does not listen with the switch on");
            for (int i = 0; i < 300 && "loading".equals(on.models().getJSONObject(0).getString("state")); i++) Thread.sleep(10);
            assertEquals("a file that is not its pin never loads", "failed", on.models().getJSONObject(0).getString("state"));
        } finally {
            on.close();
        }
        if (listening()) fail("the endpoint still listens after close");
    }
}
