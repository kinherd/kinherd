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
        @Override public long load(String path, int nCtx, int threads, int batch, String kvType, int maxTokens) {
            loaded.add(path + " ctx=" + nCtx + " t=" + threads + " b=" + batch + " kv=" + kvType + " max=" + maxTokens);
            return 42;
        }
        final List<Long> tickets = new ArrayList<>(), cancels = new ArrayList<>();
        @Override public String complete(long h, String request, LlamaEngine.ChunkSink sink, long ticket) { tickets.add(ticket); return "{\"h\":" + h + "}"; }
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
