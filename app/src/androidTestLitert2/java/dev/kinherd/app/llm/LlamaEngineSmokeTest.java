// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import android.content.Context;

import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.BeforeClass;
import org.junit.Test;
import org.junit.runner.RunWith;

import java.io.File;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;

/**
 * JNI smoke test on an arm64 device or emulator: the real libkinherd_llama.so with a tiny public GGUF (stories260K,
 * pinned in app/build.gradle.kts). It checks the plumbing (pin, load, prompt, sampling, chunks, usage, cancel), not
 * answer quality: the model is a 260K-parameter story generator.
 */
@RunWith(AndroidJUnit4.class)
public class LlamaEngineSmokeTest {
    static final String SHA = "270cba1bd5109f42d03350f60406024560464db173c0e387d91f0426d3bd256d";
    static File gguf;

    @BeforeClass public static void copyModel() throws Exception {
        if (gguf != null && gguf.isFile()) return;
        Context test = InstrumentationRegistry.getInstrumentation().getContext();
        Context app = InstrumentationRegistry.getInstrumentation().getTargetContext();
        gguf = new File(app.getCacheDir(), "stories260K.gguf");
        try (InputStream in = test.getAssets().open("stories260K.gguf"); OutputStream out = new FileOutputStream(gguf)) {
            byte[] b = new byte[1 << 16];
            for (int n; (n = in.read(b)) > 0; ) out.write(b, 0, n);
        }
    }

    // Adapters for stories260K made by ../lora/make_test_lora.py (deterministic; rerun it if the base changes)
    static final String LORA_SHA = "5e8a4111392367d72fc7aae67b2e4a57cb8c262484fd564e9905df778e059f21";
    static final String LORA_ARCH_SHA = "3983e9ad3bbba1b1a3ca2eddcf7a58efa389cc885eb68b290f3ab2e190bd6d10";
    static final String ALORA_SHA = "b50fed1eb851fdbf7f593eea8fb04d6a2084a82a362a8a9bc5f445f7532124fd";
    static final String LORA_SHAPE_SHA = "95a72b54c4c12cc21d3fe2497865f2737781c9eacb7d105368fe2518aabac1d4";

    static File asset(String name) throws Exception {
        Context test = InstrumentationRegistry.getInstrumentation().getContext();
        File f = new File(InstrumentationRegistry.getInstrumentation().getTargetContext().getCacheDir(), name);
        try (InputStream in = test.getAssets().open(name); OutputStream out = new FileOutputStream(f)) {
            byte[] b = new byte[1 << 16];
            for (int n; (n = in.read(b)) > 0; ) out.write(b, 0, n);
        }
        return f;
    }

    static String content(LlamaEngine e) throws Exception {
        return new JSONObject(e.complete(body(16), null)).getJSONArray("choices").getJSONObject(0).getJSONObject("message").optString("content");
    }

    @Test public void loraAdapterChangesTheAnswerAndBadOnesAreRefused() throws Exception {
        String base, withLora;
        try (LlamaEngine e = open()) { base = content(e); }
        LlamaEngine.Config cfg = new LlamaEngine.Config(512, 2, 64, "q8_0", 64);
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, new LlamaEngine.Adapter(asset("stories260K-lora.gguf"), LORA_SHA, 1f), cfg)) {
            JSONObject info = new JSONObject(e.info());
            assertEquals(1.0, info.getDouble("loraScale"), 1e-6);
            assertEquals("stories260K-lora.gguf", info.getJSONObject("lora").getString("file"));
            withLora = content(e);
            assertTrue("greedy answer must change with the adapter: " + withLora, !base.equals(withLora));
            assertEquals("greedy with the adapter is repeatable", withLora, content(e));
        }
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, new LlamaEngine.Adapter(asset("stories260K-lora.gguf"), LORA_SHA, 2f), cfg)) {
            assertTrue("the scale reaches llama.cpp", !withLora.equals(content(e)));
        }
        String[][] bad = {
                {"stories260K-lora-arch.gguf", LORA_ARCH_SHA, "does not fit this model"},
                {"stories260K-lora-shape.gguf", LORA_SHAPE_SHA, "does not fit this model"},
                {"stories260K-alora.gguf", ALORA_SHA, "aLoRA adapters are not supported"},
                {"stories260K-lora.gguf", ALORA_SHA, "LoRA adapter stories260K-lora.gguf: sha256 mismatch"},
        };
        for (String[] c : bad) {
            try {
                LlamaEngine.open(gguf, SHA, new LlamaEngine.Adapter(asset(c[0]), c[1], 1f), cfg).close();
                fail("loaded " + c[0]);
            } catch (LlamaException ex) {
                assertEquals(500, ex.status);
                assertTrue(ex.getMessage(), ex.getMessage().contains(c[2]));
            }
        }
        // the engine without an adapter still gives the base answer (nothing left over in the process)
        try (LlamaEngine e = open()) { assertEquals(base, content(e)); }
    }

    /** Cpus_allowed_list of one thread of this process. */
    static String allowed(String tid) throws Exception {
        for (String line : new String(java.nio.file.Files.readAllBytes(new File("/proc/self/task/" + tid + "/status").toPath()), StandardCharsets.US_ASCII).split("\n"))
            if (line.startsWith("Cpus_allowed_list:")) return line.substring(line.indexOf(':') + 1).trim();
        return null;
    }

    @Test public void withoutACpuMaskTheTunerPicksAndTheAnswerStaysTheSame() throws Exception {
        String me = String.valueOf(android.os.Process.myTid()), before = allowed(me);
        String pinnedAnswer;
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, new LlamaEngine.Config(512, 2, 64, "q8_0", 64, "0-1"))) { pinnedAnswer = content(e); } // a mask: not tuned
        try (LlamaEngine e = open()) {
            JSONObject tune = new JSONObject(e.info()).getJSONObject("tune");
            assertTrue("a choice is reported: " + tune, tune.getString("chosen").contains("thread"));
            assertTrue("the allowed CPUs are reported: " + tune, !tune.getString("allowedCpus").isEmpty());
            assertEquals("the loading thread gets its affinity back", before, allowed(me));
            assertEquals("greedy answers do not depend on the threads", pinnedAnswer, content(e));
            assertEquals("the same CPUs: no re-tune", pinnedAnswer, content(e));
            assertTrue("no re-tune while the CPU set stays: " + e.info(), !new JSONObject(e.info()).getJSONObject("tune").has("retunes"));
        }
    }

    @Test public void cpuMaskPinsTheEngineThreadsButNotTheCaller() throws Exception {
        String me = String.valueOf(android.os.Process.myTid()), before = allowed(me);
        LlamaEngine.Config cfg = new LlamaEngine.Config(512, 2, 64, "q8_0", 64, "2-3");
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, cfg)) {
            assertEquals("2-3", new JSONObject(e.info()).getString("cpuMask"));
            assertEquals("the loading thread gets its affinity back", before, allowed(me));
            int pinned = 0;
            for (String t : new File("/proc/self/task").list()) if (!t.equals(me) && "2-3".equals(allowed(t))) pinned++;
            assertTrue("a ggml worker thread runs on 2-3", pinned >= 1);
            String[] during = {null};
            assertEquals("chat.completion", new JSONObject(e.complete(body(8), c -> {
                try { if (during[0] == null) during[0] = allowed(me); } catch (Exception ex) { throw new RuntimeException(ex); }
                return true;
            })).getString("object"));
            assertEquals("ggml's thread 0 (this thread) runs on the mask while it computes", "2-3", during[0]);
            assertEquals("the answering thread gets its affinity back", before, allowed(me));
        }
        try {
            LlamaEngine.open(gguf, SHA, new LlamaEngine.Config(512, 1, 64, "q8_0", 64, "40")).close();
            fail("opened with a CPU the device does not have");
        } catch (LlamaException ex) {
            assertTrue(ex.getMessage(), ex.getMessage().contains("CPU 40 does not exist on this device"));
        }
    }

    /**
     * The default build is CPU only: gpuLayers above 0 is refused before the model loads. A -PllamaVulkan=true build
     * offloads when the device has a Vulkan GPU, and is refused the same way when it has none. gpuLayers 0 is the CPU.
     */
    @Test public void gpuLayersNeedAGpuBuild() throws Exception {
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, new LlamaEngine.Config(512, 2, 64, "q8_0", 64, null, 1))) {
            if (!dev.kinherd.app.BuildConfig.LLAMA_VULKAN) fail("a CPU-only engine accepted gpuLayers 1");
            assertEquals("llama.cpp-vulkan", new JSONObject(e.info()).getString("backend"));
            assertEquals(1, new JSONObject(e.info()).getInt("gpuLayers"));
        } catch (LlamaException ex) {
            assertTrue(ex.getMessage(), ex.getMessage().contains("no GPU backend"));
        }
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, new LlamaEngine.Config(512, 2, 64, "q8_0", 64, null, 0))) {
            assertEquals("llama.cpp-cpu", new JSONObject(e.info()).getString("backend"));
        }
    }

    static LlamaEngine open() throws LlamaException {
        return LlamaEngine.open(gguf, SHA, new LlamaEngine.Config(512, 2, 64, "q8_0", 64));
    }

    static String body(int maxTokens) throws Exception {
        byte[] req = new JSONObject().put("model", "x").put("max_tokens", maxTokens).put("temperature", 0).put("seed", 1)
                .put("messages", new JSONArray().put(new JSONObject().put("role", "user").put("content", "Once upon a time")))
                .toString().getBytes(StandardCharsets.UTF_8);
        return ChatRequest.engineBody(req, "stories260k", 64);
    }

    static String ask(String system, String user) throws Exception {
        JSONArray msgs = new JSONArray();
        if (system != null) msgs.put(new JSONObject().put("role", "system").put("content", system));
        msgs.put(new JSONObject().put("role", "user").put("content", user));
        byte[] req = new JSONObject().put("model", "x").put("max_tokens", 12).put("temperature", 0).put("seed", 1).put("messages", msgs)
                .toString().getBytes(StandardCharsets.UTF_8);
        return ChatRequest.engineBody(req, "stories260k", 64);
    }

    static final String SYS = "You are a storyteller. Answer from the facts in the user's message only, in plain words.";

    @Test public void unscopedHubJobsReuseOnlyThePublicPrefix() throws Exception {
        String q1 = ask(SYS, "FACTS: a cat sat on a red mat. QUESTION: what sat on the mat?");
        String q2 = ask(SYS, "FACTS: a dog ran to the big tree. QUESTION: where did the dog run?");
        String fresh1, fresh2;
        try (LlamaEngine e = open()) { fresh1 = text(e.complete(q1, null, LlamaEngine.SCOPE_NONE)); }
        try (LlamaEngine e = open()) { fresh2 = text(e.complete(q2, null, LlamaEngine.SCOPE_NONE)); }
        try (LlamaEngine e = open()) {
            JSONObject a = new JSONObject(e.complete(q1, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings");
            assertEquals("nothing cached at first", 0, a.getInt("cache_n"));
            JSONObject b = new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_NONE));
            int pub = b.getJSONObject("timings").getInt("cache_n");
            assertTrue("the next job reuses the instruction prefix: " + b, pub > 10);
            assertTrue("but not past it", pub < b.getJSONObject("usage").getInt("prompt_tokens") - 20);
            assertEquals("greedy answers do not depend on the cache", fresh2, text(b.toString()));
            // the very same job again: still only the public prefix (its facts and question were not kept)
            JSONObject c = new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_NONE));
            assertEquals(pub, c.getJSONObject("timings").getInt("cache_n"));
            assertEquals(fresh2, text(c.toString()));
            // the owner's endpoint keeps the whole conversation: the same request again reuses all but the last token
            e.complete(q1, null, LlamaEngine.SCOPE_OWNER);
            JSONObject d = new JSONObject(e.complete(q1, null, LlamaEngine.SCOPE_OWNER));
            assertEquals(d.getJSONObject("usage").getInt("prompt_tokens") - 1, d.getJSONObject("timings").getInt("cache_n"));
            assertEquals(fresh1, text(d.toString()));
            // a hub job after the owner's request reuses nothing of the owner's messages, even with the owner's text as
            // its own system message: only the prefix an earlier hub job left
            String probe = ask(SYS + " FACTS: a cat sat on a red mat. QUESTION: what sat on the mat?", "x");
            JSONObject f = new JSONObject(e.complete(probe, null, LlamaEngine.SCOPE_NONE));
            assertTrue("nothing of the owner's conversation: " + f, f.getJSONObject("timings").getInt("cache_n") <= pub);
            // with only owner requests before it, a hub job reuses nothing at all
            try (LlamaEngine o = open()) {
                o.complete(q1, null, LlamaEngine.SCOPE_OWNER);
                assertEquals(0, new JSONObject(o.complete(probe, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n"));
            }
            assertEquals(fresh1, text(e.complete(q1, null, LlamaEngine.SCOPE_NONE)));
            // and after hub jobs again, the next one finds the public prefix
            assertEquals(pub, new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n"));
        }
    }

    @Test public void withoutASystemMessageOnlyTheTemplateHeaderIsShared() throws Exception {
        try (LlamaEngine e = open()) {
            e.complete(ask(null, "a cat sat on a red mat"), null, LlamaEngine.SCOPE_NONE);
            int other = new JSONObject(e.complete(ask(null, "the dog ran home"), null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n");
            JSONObject same = new JSONObject(e.complete(ask(null, "the dog ran home"), null, LlamaEngine.SCOPE_NONE));
            assertEquals("the same user text again reuses no more than another one: " + same, other, same.getJSONObject("timings").getInt("cache_n"));
            assertTrue(other < same.getJSONObject("usage").getInt("prompt_tokens") - 5);
        }
    }

    @Test public void aCallerReusesItsOwnFactsAndNoOtherScopeDoes() throws Exception {
        // a sealed caller with its cache ticket: the second ask on the same facts reuses them; another caller, the
        // owner and an unscoped hub job find only the public prefix
        String facts = "FACTS: a cat sat on a red mat by the door of the old house. ";
        String q1 = ask(SYS, facts + "QUESTION: what sat on the mat?");
        String q2 = ask(SYS, facts + "QUESTION: where was the mat?");
        String a = scope(), b = scope();
        String fresh2;
        try (LlamaEngine e = open()) { fresh2 = text(e.complete(q2, null, a)); }
        try (LlamaEngine e = open()) {
            String before = e.info();
            e.complete(q1, null, LlamaEngine.SCOPE_NONE);
            int pub = new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n");
            // a re-tune between the two jobs (the app moved to another CPU set) clears the cache: the engine info says so
            assertTrue("an earlier hub job leaves its public prefix: cache_n " + pub + ", engine before " + before + ", after " + e.info(), pub > 10);
            JSONObject first = new JSONObject(e.complete(q1, null, a));
            assertEquals("a new scope finds the public prefix only", pub, first.getJSONObject("timings").getInt("cache_n"));
            JSONObject warm = new JSONObject(e.complete(q2, null, a));
            int same = warm.getJSONObject("timings").getInt("cache_n");
            assertTrue("the same caller reuses its facts: " + warm, same > pub + 10);
            assertEquals("greedy answers do not depend on the cache", fresh2, text(warm.toString()));
            assertTrue("ttft_ms is reported", warm.getJSONObject("timings").getDouble("ttft_ms") > 0);
            // another caller with the very same prompt: only the public part of it
            JSONObject other = new JSONObject(e.complete(q2, null, b));
            assertTrue("another caller does not reuse a's facts: " + other, other.getJSONObject("timings").getInt("cache_n") <= pub);
            assertEquals(fresh2, text(other.toString()));
            // b's cache now; the owner and an unscoped job find no more than the public part either
            assertTrue(new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_OWNER)).getJSONObject("timings").getInt("cache_n") <= pub);
            e.complete(q1, null, b);
            assertTrue(new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n") <= pub);
        }
    }

    @Test public void aDrafterThatDoesNotFitLeavesTheEngineAsWithout() throws Exception {
        // stories260K has no MTP head and the LoRA adapter is no model: the engine loads, says why the drafter is off,
        // and answers exactly as without one (the real drafter path is gated on the host with gemma-4-E2B + its MTP head)
        String plain;
        try (LlamaEngine e = open()) { plain = content(e); }
        LlamaEngine.Config cfg = new LlamaEngine.Config(512, 2, 64, "q8_0", 64);
        File notAModel = asset("stories260K-lora.gguf");
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, null, new LlamaEngine.Drafter(notAModel, LORA_SHA, 3), cfg)) {
            JSONObject info = new JSONObject(e.info());
            assertTrue("drafter off: " + info, info.getString("mtp").startsWith("off: "));
            assertEquals("stories260K-lora.gguf", info.getJSONObject("mtpFile").getString("file"));
            assertEquals(plain, content(e));
            assertEquals(0, new JSONObject(e.complete(body(16), null)).getJSONObject("timings").getInt("draft_n"));
        }
        try (LlamaEngine e = LlamaEngine.open(gguf, SHA, null, new LlamaEngine.Drafter(gguf, SHA, 3), cfg)) {
            JSONObject info = new JSONObject(e.info());
            assertTrue("a model without an MTP head is no drafter: " + info, info.getString("mtp").startsWith("off: "));
            assertEquals(plain, content(e));
        }
        // a drafter that is not the pinned file never reaches llama.cpp
        try {
            LlamaEngine.open(gguf, SHA, null, new LlamaEngine.Drafter(notAModel, SHA, 3), cfg).close();
            fail("opened a drafter that does not match its pin");
        } catch (LlamaException ex) {
            assertTrue(ex.getMessage(), ex.getMessage().startsWith("MTP drafter stories260K-lora.gguf: "));
        }
    }

    static String scope() { return LlamaEngine.scopeOfTicket(ChatRequest.newCacheTicket(ChatRequest.newTicketKey())); }

    @Test public void aSealedCallersSystemTextIsNeverPublished() throws Exception {
        // only an unscoped hub job (the hub reads its text anyway) leaves a public prefix; a sealed caller's system
        // messages stay its own, so another caller, the owner or a hub job cannot confirm them by timing
        String q1 = ask(SYS, "FACTS: a cat sat on a red mat. QUESTION: what sat on the mat?");
        String q2 = ask(SYS, "FACTS: a dog ran to the big tree. QUESTION: where did the dog run?");
        try (LlamaEngine e = open()) {
            e.complete(q1, null, scope());
            assertEquals("another caller", 0, new JSONObject(e.complete(q2, null, scope())).getJSONObject("timings").getInt("cache_n"));
            e.complete(q1, null, scope());
            assertEquals("the owner", 0, new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_OWNER)).getJSONObject("timings").getInt("cache_n"));
            e.complete(q1, null, scope());
            assertEquals("an unscoped hub job", 0, new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n"));
            // that unscoped job published its own public part
            assertTrue(new JSONObject(e.complete(q1, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n") > 10);
        }
    }

    @Test public void aCallersCacheEndsWhenAnotherScopeRuns() throws Exception {
        String facts = "FACTS: a cat sat on a red mat by the door of the old house. ";
        String q1 = ask(SYS, facts + "QUESTION: what sat on the mat?"), q2 = ask(SYS, facts + "QUESTION: where was the mat?");
        String a = scope();
        try (LlamaEngine e = open()) {
            e.complete(q1, null, LlamaEngine.SCOPE_NONE);
            int pub = new JSONObject(e.complete(q2, null, LlamaEngine.SCOPE_NONE)).getJSONObject("timings").getInt("cache_n");
            for (String between : new String[] {LlamaEngine.SCOPE_OWNER, LlamaEngine.SCOPE_NONE}) {
                e.complete(q1, null, a);
                assertTrue("a warm", new JSONObject(e.complete(q2, null, a)).getJSONObject("timings").getInt("cache_n") > pub + 10);
                e.complete(q1, null, between);
                int after = new JSONObject(e.complete(q2, null, a)).getJSONObject("timings").getInt("cache_n");
                assertTrue("a after " + (between.isEmpty() ? "a hub job" : between) + ": " + after, after <= pub);
            }
        }
    }

    static String text(String completion) throws Exception {
        return new JSONObject(completion).getJSONArray("choices").getJSONObject(0).getJSONObject("message").optString("content");
    }

    @Test public void deviceAndLibrary() throws Exception {
        assertTrue("emulator/device must have arm64 dotprod + fp16", LlamaEngine.deviceSupported());
        String v = LlamaEngine.version();
        assertTrue(v, v.endsWith(" 3f5f750e36326aea4d65c7623e7d597a33e395d65f4d76e5e0532171f252532b"));
    }

    @Test public void completesAndReportsUsage() throws Exception {
        try (LlamaEngine e = open()) {
            JSONObject info = new JSONObject(e.info());
            assertEquals(512, info.getInt("nCtx"));
            assertEquals("llama.cpp-cpu", info.getString("backend"));
            assertEquals("q8_0 does not fit its head size 8: f16 fallback", "f16", info.getString("kvType"));
            JSONObject r = new JSONObject(e.complete(body(16), null));
            assertEquals("chat.completion", r.getString("object"));
            assertEquals("stories260k", r.getString("model"));
            JSONObject c = r.getJSONArray("choices").getJSONObject(0);
            assertEquals("assistant", c.getJSONObject("message").getString("role"));
            assertTrue(c.getString("finish_reason"), List.of("stop", "length").contains(c.getString("finish_reason")));
            JSONObject u = r.getJSONObject("usage");
            assertTrue(u.toString(), u.getInt("prompt_tokens") > 3);
            assertTrue(u.toString(), u.getInt("completion_tokens") >= 1 && u.getInt("completion_tokens") <= 16);
            assertEquals(u.getInt("prompt_tokens") + u.getInt("completion_tokens"), u.getInt("total_tokens"));
            assertNotNull(r.getJSONObject("timings"));
            assertEquals(u.getInt("prompt_tokens"), ChatRequest.usage(r.toString()).getInt("input_tokens"));

            // the same request again: greedy, so the same answer (prompt prefix reuse must not change it)
            JSONObject r2 = new JSONObject(e.complete(body(16), null));
            assertEquals(c.getJSONObject("message").optString("content"),
                    r2.getJSONArray("choices").getJSONObject(0).getJSONObject("message").optString("content"));
        }
    }

    @Test public void streamsChunksThatAddUpToTheAnswer() throws Exception {
        try (LlamaEngine e = open()) {
            List<JSONObject> chunks = new ArrayList<>();
            JSONObject r = new JSONObject(e.complete(body(16), c -> {
                try { chunks.add(new JSONObject(c)); } catch (Exception ex) { throw new RuntimeException(ex); }
                return true;
            }));
            assertTrue(chunks.size() >= 2);
            StringBuilder text = new StringBuilder();
            for (JSONObject ch : chunks) {
                assertEquals("chat.completion.chunk", ch.getString("object"));
                assertEquals(r.getString("id"), ch.getString("id"));
                JSONObject d = ch.getJSONArray("choices").getJSONObject(0).getJSONObject("delta");
                if (d.has("content") && !d.isNull("content")) text.append(d.getString("content"));
            }
            assertEquals("assistant", chunks.get(0).getJSONArray("choices").getJSONObject(0).getJSONObject("delta").getString("role"));
            JSONObject last = chunks.get(chunks.size() - 1).getJSONArray("choices").getJSONObject(0);
            assertEquals(r.getJSONArray("choices").getJSONObject(0).getString("finish_reason"), last.getString("finish_reason"));
            assertEquals(r.getJSONArray("choices").getJSONObject(0).getJSONObject("message").optString("content"), text.toString());
        }
    }

    @Test public void deepJsonIsRefusedInNativeCodeToo() throws Exception {
        // straight to the engine, past the Java checks: the depth-capped parser refuses it, the process survives
        try (LlamaEngine e = open()) {
            String deep = "{\"messages\":" + "[".repeat(200_000) + "]".repeat(200_000) + "}";
            try { e.complete(deep, null); fail("accepted"); }
            catch (LlamaException ex) { assertEquals(400, ex.status); assertTrue(ex.getMessage(), ex.getMessage().contains("nested deeper")); }
            assertEquals("chat.completion", new JSONObject(e.complete(body(4), null)).getString("object"));
        }
    }

    @Test public void sinkCanCancel() throws Exception {
        try (LlamaEngine e = open()) {
            int[] n = {0};
            try {
                e.complete(body(64), c -> ++n[0] < 3);
                fail("not cancelled");
            } catch (LlamaException ex) {
                assertEquals(499, ex.status);
            }
            // the engine still works after a cancel
            assertEquals("chat.completion", new JSONObject(e.complete(body(4), null)).getString("object"));
        }
    }

    @Test public void refusesAWrongPinAndABadRequest() throws Exception {
        try {
            LlamaEngine.open(gguf, "0".repeat(64), LlamaEngine.Config.defaults());
            fail("loaded with a wrong pin");
        } catch (LlamaException ex) {
            assertEquals(500, ex.status);
            assertTrue(ex.getMessage(), ex.getMessage().startsWith("model sha256 mismatch"));
        }
        try (LlamaEngine e = open()) {
            try { e.complete("{\"messages\":[]}", null); fail(); } catch (LlamaException ex) { assertEquals(400, ex.status); }
            // a prompt longer than the context is refused, not truncated
            StringBuilder big = new StringBuilder();
            for (int i = 0; i < 400; i++) big.append("Once upon a time there was a dog. ");
            String req = new JSONObject().put("max_tokens", 4).put("messages",
                    new JSONArray().put(new JSONObject().put("role", "user").put("content", big.toString()))).toString();
            try { e.complete(req, null); fail(); } catch (LlamaException ex) { assertEquals(400, ex.status); }
        }
    }
}
