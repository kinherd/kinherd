// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.chat;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import dev.kinherd.app.config.ConfigEdits;
import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.model.ManifestException;
import dev.kinherd.app.model.ModelManifest;
import dev.kinherd.app.model.PackageInstaller;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

/** Chat (GGUF) packages: the manifest, the download cap and the gateway.conf switch. */
public class ChatPackageTest {
    public static JSONObject chat() throws Exception {
        return new JSONObject().put("schema", 1).put("id", "gemma-4-e4b-it").put("version", "1").put("task", "chat")
                .put("file", "gemma-4-E4B-it-Q4_0.gguf").put("sha256", "a".repeat(64)).put("runtime", "llama.cpp")
                .put("accelerators", new JSONArray().put("cpu")).put("memoryMB", 5000);
    }

    static String refused(JSONObject o) {
        try { ModelManifest.parse(o.toString()); fail("accepted " + o); return null; }
        catch (ManifestException e) { return e.getMessage(); }
    }

    @Test public void parsesAChatPackage() throws Exception {
        ModelManifest m = ModelManifest.parse(chat().put("llm", new JSONObject().put("contextSize", 4096).put("threads", 4)
                .put("kvType", "q8_0").put("maxTokens", 2048)).toString());
        assertTrue(m.isChat());
        assertEquals(ModelManifest.Task.CHAT, m.task);
        assertEquals("llama.cpp", m.runtime);
        assertNull(m.input);
        assertNull(m.output);
        assertEquals(4096, m.llm.contextSize);
        assertEquals("q8_0", m.llm.kvType);
        assertEquals(2048, m.llm.maxTokens);
        assertEquals(0, m.llm.batch); // engine default
        assertEquals("text", m.inputSummary());
        assertEquals("chat", m.outputSummary());
        assertEquals(ModelManifest.Llm.DEFAULTS, ModelManifest.parse(chat().toString()).llm);
    }

    @Test public void refusesWhatAChatPackageMayNotHave() throws Exception {
        assertTrue(refused(chat().put("file", "m.tflite")).contains("a chat model must end in .gguf"));
        assertTrue(refused(chat().put("runtime", "litert")).contains("a chat model needs \"llama.cpp\""));
        assertTrue(refused(chat().put("accelerators", new JSONArray().put("gpu"))).contains("[\"cpu\"] only"));
        assertTrue(refused(chat().put("input", new JSONObject())).contains("input: not used by a chat model"));
        assertTrue(refused(chat().put("output", new JSONObject())).contains("output: not used by a chat model"));
        assertTrue(refused(chat().put("llm", new JSONObject().put("contextSize", 65536))).contains("llm.contextSize: must be an integer 256..32768"));
        assertTrue(refused(chat().put("llm", new JSONObject().put("kvType", "q4_0"))).contains("llm.kvType"));
        assertTrue(refused(chat().put("llm", new JSONObject().put("args", "-ngl 99"))).contains("llm.args: unknown field"));
        assertTrue(refused(chat().put("llm", new JSONObject().put("contextSize", 1024).put("maxTokens", 2048))).contains("at most contextSize"));
        // the other way round: an image model keeps its rules
        JSONObject img = new JSONObject(chat().toString()).put("task", "image-embedding").put("file", "m.gguf").put("runtime", "llama.cpp");
        String e = refused(img);
        assertTrue(e, e.contains("file: must end in .tflite") && e.contains("runtime: only \"litert\"") && e.contains("input: object required"));
        assertTrue(refused(new JSONObject(chat().toString()).put("task", "image-embedding").put("llm", new JSONObject())).contains("llm: only for task \"chat\""));
    }

    static JSONObject withLora(Object scale) throws Exception {
        JSONObject llm = new JSONObject().put("lora", "ad.gguf");
        if (scale != null) llm.put("loraScale", scale);
        return chat().put("files", new JSONArray().put(new JSONObject().put("name", "ad.gguf").put("sha256", "b".repeat(64)))).put("llm", llm);
    }

    @Test public void parsesALoraAdapter() throws Exception {
        ModelManifest.Llm l = ModelManifest.parse(withLora(0.75).toString()).llm;
        assertEquals("ad.gguf", l.lora);
        assertEquals("b".repeat(64), l.loraSha256); // from the signed files[] entry
        assertEquals(0.75f, l.scale(), 0f);
        assertEquals(1f, ModelManifest.parse(withLora(null).toString()).llm.scale(), 0f);
        assertEquals(2f, ModelManifest.parse(withLora(2).toString()).llm.scale(), 0f);
        assertNull(ModelManifest.parse(chat().toString()).llm.lora);
    }

    @Test public void refusesABadLoraAdapter() throws Exception {
        assertTrue(refused(chat().put("llm", new JSONObject().put("lora", "ad.gguf"))).contains("llm.lora: ad.gguf must be listed in files[]"));
        JSONObject notGguf = withLora(null); notGguf.getJSONObject("llm").put("lora", "ad.bin");
        assertTrue(refused(notGguf).contains("llm.lora: must end in .gguf"));
        JSONObject path = withLora(null); path.getJSONObject("llm").put("lora", "../ad.gguf");
        assertTrue(refused(path).contains("llm.lora: must be a plain file name"));
        JSONObject same = withLora(null); same.getJSONObject("llm").put("lora", "gemma-4-E4B-it-Q4_0.gguf");
        assertTrue(refused(same).contains("llm.lora: must differ from file"));
        for (Object bad : new Object[]{0, 0.001, 2.5, -1, "0.75", true})
            assertTrue(bad.toString(), refused(withLora(bad)).contains("llm.loraScale: must be a number 0.01..2"));
        assertTrue(refused(chat().put("llm", new JSONObject().put("loraScale", 0.5))).contains("llm.loraScale: only with llm.lora"));
    }

    static JSONObject withMtp(Object draft) throws Exception {
        JSONObject llm = new JSONObject().put("mtp", "mtp.gguf");
        if (draft != null) llm.put("mtpDraft", draft);
        return chat().put("files", new JSONArray().put(new JSONObject().put("name", "mtp.gguf").put("sha256", "c".repeat(64)))).put("llm", llm);
    }

    @Test public void parsesAnMtpDrafter() throws Exception {
        ModelManifest.Llm l = ModelManifest.parse(withMtp(2).toString()).llm;
        assertEquals("mtp.gguf", l.mtp);
        assertEquals("c".repeat(64), l.mtpSha256); // from the signed files[] entry
        assertEquals(2, l.draft());
        assertEquals(3, ModelManifest.parse(withMtp(null).toString()).llm.draft()); // the default
        assertNull(ModelManifest.parse(chat().toString()).llm.mtp); // off unless the package names a drafter
        // with an adapter as well: both pinned from files[]
        JSONObject both = withLora(null);
        both.getJSONArray("files").put(new JSONObject().put("name", "mtp.gguf").put("sha256", "c".repeat(64)));
        both.getJSONObject("llm").put("mtp", "mtp.gguf");
        ModelManifest.Llm b = ModelManifest.parse(both.toString()).llm;
        assertEquals("b".repeat(64), b.loraSha256);
        assertEquals("c".repeat(64), b.mtpSha256);
    }

    @Test public void refusesABadMtpDrafter() throws Exception {
        assertTrue(refused(chat().put("llm", new JSONObject().put("mtp", "mtp.gguf"))).contains("llm.mtp: mtp.gguf must be listed in files[]"));
        JSONObject notGguf = withMtp(null); notGguf.getJSONObject("llm").put("mtp", "mtp.bin");
        assertTrue(refused(notGguf).contains("llm.mtp: must end in .gguf"));
        JSONObject path = withMtp(null); path.getJSONObject("llm").put("mtp", "../mtp.gguf");
        assertTrue(refused(path).contains("llm.mtp: must be a plain file name"));
        JSONObject same = withMtp(null); same.getJSONObject("llm").put("mtp", "gemma-4-E4B-it-Q4_0.gguf");
        assertTrue(refused(same).contains("llm.mtp: must differ from file and lora"));
        JSONObject asLora = withLora(null); asLora.getJSONObject("llm").put("mtp", "ad.gguf");
        assertTrue(refused(asLora).contains("llm.mtp: must differ from file and lora"));
        for (Object bad : new Object[]{0, 9, -1, "3", 2.5, true})
            assertTrue(bad.toString(), refused(withMtp(bad)).contains("llm.mtpDraft: must be an integer 1..8"));
        assertTrue(refused(chat().put("llm", new JSONObject().put("mtpDraft", 3))).contains("llm.mtpDraft: only with llm.mtp"));
    }

    @Test public void gpuLayersIsAnIntegerUpTo999() throws Exception {
        assertEquals(99, ModelManifest.parse(chat().put("llm", new JSONObject().put("gpuLayers", 99)).toString()).llm.gpuLayers);
        assertEquals(0, ModelManifest.parse(chat().toString()).llm.gpuLayers);
        for (Object bad : new Object[]{-1, 1000, "99", 1.5})
            assertTrue(bad.toString(), refused(chat().put("llm", new JSONObject().put("gpuLayers", bad))).contains("llm.gpuLayers: must be an integer 0..999"));
    }

    @Test public void cpuMaskPinsTheEngineThreads() throws Exception {
        assertEquals("4-7", ModelManifest.parse(chat().put("llm", new JSONObject().put("cpuMask", "4-7")).toString()).llm.cpuMask);
        assertEquals("6,7", ModelManifest.parse(chat().put("llm", new JSONObject().put("cpuMask", "6,7").put("threads", 2)).toString()).llm.cpuMask);
        assertNull(ModelManifest.parse(chat().toString()).llm.cpuMask);
        assertTrue(refused(chat().put("llm", new JSONObject().put("cpuMask", "6,7"))).contains("llm.cpuMask: fewer CPUs than threads (4)"));
        for (Object bad : new Object[]{"7-4", "4-7 ", "64", 47, "x"})
            assertTrue(bad.toString(), refused(chat().put("llm", new JSONObject().put("cpuMask", bad))).contains("llm.cpuMask: must look like"));
    }

    @Test public void eightGiBCapForChatPackagesOnly() throws Exception {
        assertEquals(8L << 30, PackageInstaller.maxModelBytes(ModelManifest.parse(chat().toString())));
        ModelManifest img = ModelManifest.parse(new JSONObject().put("schema", 1).put("id", "clip").put("version", "1").put("task", "image-embedding")
                .put("file", "m.tflite").put("sha256", "0".repeat(64)).put("runtime", "litert").put("accelerators", new JSONArray().put("gpu"))
                .put("input", new JSONObject().put("kind", "image").put("size", 4).put("preprocess", "resize").put("layout", "NHWC")
                        .put("dtype", "float32").put("mean", new JSONArray("[0,0,0]")).put("std", new JSONArray("[1,1,1]")))
                .put("output", new JSONObject().put("kind", "embedding").put("dim", 2)).put("memoryMB", 10).toString());
        assertEquals(4L << 30, PackageInstaller.maxModelBytes(img));
        assertEquals(PackageInstaller.MAX_MODEL, PackageInstaller.maxModelBytes(img));
    }

    @Test public void chatEngineIsOffByDefaultAndOnlyTheOwnerTurnsItOn() throws Exception {
        JSONObject min = new JSONObject().put("keystore_password", "pw").put("tokens", new JSONObject().put("t".repeat(32), "mac"));
        GatewayConfig c = GatewayConfig.parse(min.toString(), "Pixel");
        assertFalse(c.chatEngine);
        assertEquals(8089, c.chatEndpointPort);
        GatewayConfig on = GatewayConfig.parse(min.put("chatEngine", true).put("chatEndpointPort", 18089).toString(), "Pixel");
        assertTrue(on.chatEngine);
        assertEquals(18089, on.chatEndpointPort);
        assertFalse("a recipe may not turn the chat engine on", ConfigEdits.RECIPE_KEYS.contains("chatEngine"));
        assertFalse("the port is not a recipe key", ConfigEdits.RECIPE_KEYS.contains("chatEndpointPort"));
    }

    @Test public void theSettingsSwitchWritesChatEngineAndKeepsTheRest() throws Exception {
        JSONObject conf = new JSONObject().put("keystore_password", "pw").put("tokens", new JSONObject().put("t".repeat(32), "mac"))
                .put("keepAwake", true).put("chatEndpointPort", 18089);
        String on = ConfigEdits.set(conf.toString(), "chatEngine", true, null, "Pixel").text; // the edit Settings → Chat engine asks GatewayActions.setConfig for (the reload itself: emulator check)
        GatewayConfig c = GatewayConfig.parse(on, "Pixel");
        assertTrue(c.chatEngine);
        assertTrue("other keys are kept", c.keepAwake);
        assertEquals(18089, c.chatEndpointPort);
        assertFalse(GatewayConfig.parse(ConfigEdits.set(on, "chatEngine", false, null, "Pixel").text, "Pixel").chatEngine);
    }
}
