// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.llm;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;
import static org.junit.Assert.fail;

import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.List;

public class LlamaEngineTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    /** Records what reached "llama.cpp". */
    static final class FakeNative implements LlamaEngine.Native {
        final List<String> loaded = new ArrayList<>();
        int freed, cancelled;
        @Override public long load(String path, String loraPath, float loraScale, int nCtx, int threads, int batch, String kvType, int maxTokens, String cpuMask, int gpuLayers,
                                   String mtpPath, int mtpDraft) {
            loaded.add(path + (loraPath == null ? "" : " lora=" + loraPath + ":" + loraScale) + " ctx=" + nCtx + " t=" + threads + " b=" + batch + " kv=" + kvType + " max=" + maxTokens
                    + (cpuMask == null ? "" : " mask=" + cpuMask) + (gpuLayers == 0 ? "" : " ngl=" + gpuLayers) + (mtpPath == null ? "" : " mtp=" + mtpPath + ":" + mtpDraft));
            return 42;
        }
        final List<Long> tickets = new ArrayList<>(), cancels = new ArrayList<>();
        @Override public String complete(long h, String request, LlamaEngine.ChunkSink sink, long ticket, String scope) { tickets.add(ticket); return "{\"h\":" + h + "}"; }
        @Override public String info(long h) { return "{}"; }
        @Override public void cancel(long h, long upto) { cancelled++; cancels.add(upto); }
        @Override public void free(long h) { freed++; }
    }

    static LlamaEngine.Opener plainFiles() {
        return f -> new LlamaEngine.Opened() {
            final InputStream in = new FileInputStream(f);
            @Override public InputStream stream() { return in; }
            @Override public String loadPath() { return f.getPath(); }
            @Override public void close() throws IOException { in.close(); }
        };
    }

    File gguf(String content) throws IOException {
        File f = tmp.newFile("m.gguf");
        Files.write(f.toPath(), content.getBytes(StandardCharsets.UTF_8));
        return f;
    }

    static final String SHA_GGUF = "a0f4eb3d05d1b5fdc8a5bb7e1fbc6ac1ab0a4bc8e1f1dbb5c1c6d6ba1e0ad5a4"; // not the file's

    @Test public void loadsAFileThatMatchesItsPin() throws Exception {
        File f = gguf("GGUF test");
        FakeNative n = new FakeNative();
        try (LlamaEngine e = LlamaEngine.open(f, GgufPin.sha256Hex(new FileInputStream(f)), LlamaEngine.Config.defaults(), n, plainFiles())) {
            assertEquals("{\"h\":42}", e.complete("{}", null));
        }
        assertEquals(List.of(f.getPath() + " ctx=4096 t=4 b=512 kv=q8_0 max=4096"), n.loaded);
        assertEquals(1, n.freed);
    }

    File adapter(String content) throws IOException {
        File f = tmp.newFile("ad.gguf");
        Files.write(f.toPath(), content.getBytes(StandardCharsets.UTF_8));
        return f;
    }

    static String sha(File f) throws IOException { try (InputStream in = new FileInputStream(f)) { return GgufPin.sha256Hex(in); } }

    @Test public void gpuLayersReachTheEngineAndAreChecked() throws Exception {
        File f = gguf("GGUF test");
        FakeNative n = new FakeNative();
        LlamaEngine.open(f, sha(f), new LlamaEngine.Config(4096, 4, 512, "q8_0", 4096, null, 99), n, plainFiles()).close();
        assertEquals(List.of(f.getPath() + " ctx=4096 t=4 b=512 kv=q8_0 max=4096 ngl=99"), n.loaded);
        FakeNative m = new FakeNative();
        try { LlamaEngine.open(f, sha(f), new LlamaEngine.Config(4096, 4, 512, "q8_0", 4096, null, 1000), m, plainFiles()); fail("opened with 1000"); }
        catch (LlamaException e) { assertTrue(e.getMessage(), e.getMessage().contains("gpuLayers must be 0..999")); }
        assertTrue(m.loaded.isEmpty());
    }

    @Test public void anInterruptStopsTheLoadBeforeLlamaCppReadsTheFile() throws Exception {
        File f = gguf("GGUF test");
        String pin = sha(f);
        FakeNative n = new FakeNative();
        Thread.currentThread().interrupt();
        try { LlamaEngine.open(f, pin, LlamaEngine.Config.defaults(), n, plainFiles()); fail("loaded"); }
        catch (LlamaException e) { assertTrue(e.getMessage(), e.getMessage().contains("stopped")); }
        finally { Thread.interrupted(); }
        assertTrue(n.loaded.isEmpty());
    }

    @Test public void theCpuMaskReachesTheEngineAndIsChecked() throws Exception {
        File f = gguf("GGUF test");
        FakeNative n = new FakeNative();
        LlamaEngine.open(f, sha(f), new LlamaEngine.Config(4096, 2, 512, "q8_0", 4096, "6,7"), n, plainFiles()).close();
        assertEquals(List.of(f.getPath() + " ctx=4096 t=2 b=512 kv=q8_0 max=4096 mask=6,7"), n.loaded);
        for (String[] c : new String[][]{{"7-4", "cpuMask must look like"}, {"6,7", "cpuMask has fewer CPUs than threads"}}) {
            FakeNative m = new FakeNative();
            try { LlamaEngine.open(f, sha(f), new LlamaEngine.Config(4096, 4, 512, "q8_0", 4096, c[0]), m, plainFiles()); fail("opened with " + c[0]); }
            catch (LlamaException e) { assertTrue(e.getMessage(), e.getMessage().contains(c[1])); }
            assertTrue(m.loaded.isEmpty());
        }
    }

    @Test public void loadsAPinnedLoraAdapterWithItsScale() throws Exception {
        File f = gguf("GGUF test"), a = adapter("GGUF adapter");
        FakeNative n = new FakeNative();
        try (LlamaEngine e = LlamaEngine.open(f, sha(f), new LlamaEngine.Adapter(a, sha(a), 0.75f), LlamaEngine.Config.defaults(), n, plainFiles())) {
            assertEquals("{\"h\":42}", e.complete("{}", null));
        }
        assertEquals(List.of(f.getPath() + " lora=" + a.getPath() + ":0.75 ctx=4096 t=4 b=512 kv=q8_0 max=4096"), n.loaded);
        try (LlamaEngine e = LlamaEngine.open(f, sha(f), new LlamaEngine.Adapter(a, sha(a), 0.75f), LlamaEngine.Config.defaults(), new FakeNative(), plainFiles())) {
            org.json.JSONObject lo = new org.json.JSONObject(e.info()).getJSONObject("lora");
            assertEquals("ad.gguf", lo.getString("file"));
            assertEquals(sha(a).substring(0, 12), lo.getString("sha256"));
        }
        // an adapter the opener cannot open: the error names the file, not its path
        try {
            LlamaEngine.open(f, sha(f), new LlamaEngine.Adapter(a, sha(a), 1f), LlamaEngine.Config.defaults(), new FakeNative(),
                    x -> { if (x.equals(a)) throw new IOException(x.getPath() + ": open failed: EACCES"); return plainFiles().open(x); });
            fail("opened");
        } catch (LlamaException e) {
            assertEquals("cannot open LoRA adapter ad.gguf", e.getMessage());
        }
    }

    @Test public void loadsAPinnedMtpDrafterAndRefusesABadOneBeforeLlamaSeesIt() throws Exception {
        File f = gguf("GGUF test"), d = tmp.newFile("mtp.gguf");
        Files.write(d.toPath(), "GGUF drafter".getBytes(StandardCharsets.UTF_8));
        FakeNative n = new FakeNative();
        try (LlamaEngine e = LlamaEngine.open(f, sha(f), null, new LlamaEngine.Drafter(d, sha(d), 3), LlamaEngine.Config.defaults(), n, plainFiles())) {
            org.json.JSONObject mo = new org.json.JSONObject(e.info()).getJSONObject("mtpFile");
            assertEquals("mtp.gguf", mo.getString("file"));
            assertEquals(sha(d).substring(0, 12), mo.getString("sha256"));
        }
        assertEquals(List.of(f.getPath() + " ctx=4096 t=4 b=512 kv=q8_0 max=4096 mtp=" + d.getPath() + ":3"), n.loaded);
        // a drafter that is not the pinned one, a bad pin, or a draft size out of bounds: nothing reaches llama.cpp
        FakeNative m = new FakeNative();
        String other = "0000000000000000000000000000000000000000000000000000000000000000";
        for (LlamaEngine.Drafter bad : new LlamaEngine.Drafter[] {new LlamaEngine.Drafter(d, other, 3), new LlamaEngine.Drafter(d, "nothex", 3),
                new LlamaEngine.Drafter(d, sha(d), 0), new LlamaEngine.Drafter(d, sha(d), 9), new LlamaEngine.Drafter(new File(d.getParent(), "gone.gguf"), sha(d), 3)}) {
            try {
                LlamaEngine.open(f, sha(f), null, bad, LlamaEngine.Config.defaults(), m, plainFiles()).close();
                fail("opened with " + bad.file.getName() + " " + bad.sha256 + " " + bad.draft);
            } catch (LlamaException e) {
                assertEquals(500, e.status);
                assertTrue(e.getMessage(), e.getMessage().contains("MTP drafter") || e.getMessage().contains("mtpDraft"));
                assertFalse(e.getMessage(), e.getMessage().contains(d.getParent()));
            }
        }
        assertEquals(List.of(), m.loaded);
    }

    @Test public void refusesABadAdapterBeforeLlamaSeesIt() throws Exception {
        File f = gguf("GGUF test"), a = adapter("GGUF swapped adapter");
        String[][] cases = {
                {SHA_GGUF, "0.75", "LoRA adapter ad.gguf: sha256 mismatch: pinned a0f4eb3d05d1"},
                {null, "0", "loraScale must be 0.01..2"},
                {null, "2.5", "loraScale must be 0.01..2"},
                {null, "NaN", "loraScale must be 0.01..2"},
                {null, "-1", "loraScale must be 0.01..2"},
                {"nothex", "1", "LoRA adapter pin: sha256 must be 64 lowercase hex"},
        };
        for (String[] c : cases) {
            FakeNative n = new FakeNative();
            try {
                LlamaEngine.open(f, sha(f), new LlamaEngine.Adapter(a, c[0] == null ? sha(a) : c[0], Float.parseFloat(c[1])), LlamaEngine.Config.defaults(), n, plainFiles());
                fail("loaded with " + String.join(",", c[0] == null ? "pin" : c[0], c[1]));
            } catch (LlamaException e) {
                assertEquals(500, e.status);
                assertTrue(e.getMessage(), e.getMessage().contains(c[2]));
            }
            assertTrue("llama.cpp must not be called", n.loaded.isEmpty());
        }
        assertTrue(a.delete());
        FakeNative n = new FakeNative();
        try { LlamaEngine.open(f, sha(f), new LlamaEngine.Adapter(a, SHA_GGUF, 1f), LlamaEngine.Config.defaults(), n, plainFiles()); fail("loaded without the adapter file"); }
        catch (LlamaException e) { assertTrue(e.getMessage(), e.getMessage().contains("LoRA adapter file missing: ad.gguf")); }
        assertTrue(n.loaded.isEmpty());
    }

    @Test public void refusesAFileWhoseShaDiffersBeforeLlamaSeesIt() throws Exception {
        File f = gguf("GGUF swapped");
        FakeNative n = new FakeNative();
        try {
            LlamaEngine.open(f, SHA_GGUF, LlamaEngine.Config.defaults(), n, plainFiles());
            fail("loaded a file with the wrong digest");
        } catch (LlamaException e) {
            assertEquals(500, e.status);
            assertEquals("unavailable", e.code);
            assertTrue(e.getMessage(), e.getMessage().startsWith("model sha256 mismatch: pinned a0f4eb3d05d1"));
        }
        assertTrue("llama.cpp must not be called", n.loaded.isEmpty());
    }

    @Test public void refusesABadPinAMissingFileAndABadConfig() throws Exception {
        File f = gguf("GGUF");
        FakeNative n = new FakeNative();
        String good = GgufPin.sha256Hex(new FileInputStream(f));
        expect500(() -> LlamaEngine.open(f, good.toUpperCase(), LlamaEngine.Config.defaults(), n, plainFiles()), "sha256 must be 64 lowercase hex");
        expect500(() -> LlamaEngine.open(f, null, LlamaEngine.Config.defaults(), n, plainFiles()), "sha256 must be 64 lowercase hex");
        expect500(() -> LlamaEngine.open(new File(tmp.getRoot(), "gone.gguf"), good, LlamaEngine.Config.defaults(), n, plainFiles()), "model file missing");
        expect500(() -> LlamaEngine.open(f, good, new LlamaEngine.Config(4096, 4, 512, "q4_0", 4096), n, plainFiles()), "kvType must be q8_0 or f16");
        expect500(() -> LlamaEngine.open(f, good, new LlamaEngine.Config(65536, 4, 512, "q8_0", 4096), n, plainFiles()), "contextSize must be");
        expect500(() -> LlamaEngine.open(f, good, new LlamaEngine.Config(4096, 64, 512, "q8_0", 4096), n, plainFiles()), "threads must be");
        expect500(() -> LlamaEngine.open(f, good, new LlamaEngine.Config(2048, 4, 512, "q8_0", 4096), n, plainFiles()), "maxTokens must be");
        assertTrue(n.loaded.isEmpty());
    }

    @Test public void ticketsIncreaseAndCloseCancelsEveryIssuedOne() throws Exception {
        File f = gguf("GGUF");
        FakeNative n = new FakeNative();
        LlamaEngine e = LlamaEngine.open(f, GgufPin.sha256Hex(new FileInputStream(f)), LlamaEngine.Config.defaults(), n, plainFiles());
        e.complete("{}", null);
        e.complete("{}", null);
        assertEquals(List.of(1L, 2L), n.tickets);
        e.cancel(); // idle: nothing to cancel, so the next request is not hit
        assertEquals(0, n.cancelled);
        e.close();
        assertEquals("close cancels up to the last issued ticket", List.of(2L), n.cancels);
    }

    @Test public void closedEngineRefusesRequests() throws Exception {
        File f = gguf("GGUF");
        FakeNative n = new FakeNative();
        LlamaEngine e = LlamaEngine.open(f, GgufPin.sha256Hex(new FileInputStream(f)), LlamaEngine.Config.defaults(), n, plainFiles());
        e.close();
        e.close();
        assertEquals(1, n.freed);
        try { e.complete("{}", null); fail(); } catch (LlamaException ex) { assertEquals(503, ex.status); }
    }

    @Test public void cpuFeatureCheck() {
        assertTrue(LlamaEngine.cpuHasFeatures("processor : 0\nFeatures : fp asimd evtstrm aes pmull sha1 sha2 crc32 atomics fphp asimdhp cpuid asimdrdm lrcpc dcpop asimddp\n"
                + "processor : 1\nFeatures : fp asimd asimdhp asimddp\n"));
        assertFalse("one core without dotprod", LlamaEngine.cpuHasFeatures("Features : fp asimd asimdhp asimddp\nFeatures : fp asimd evtstrm crc32\n"));
        assertFalse("no Features line", LlamaEngine.cpuHasFeatures("processor : 0\n"));
    }

    interface Call { void run() throws Exception; }

    static void expect500(Call c, String msg) throws Exception {
        try { c.run(); fail("expected a refusal: " + msg); }
        catch (LlamaException e) {
            assertEquals(500, e.status);
            assertTrue(e.getMessage() + " should contain " + msg, e.getMessage().contains(msg));
        }
    }
}
