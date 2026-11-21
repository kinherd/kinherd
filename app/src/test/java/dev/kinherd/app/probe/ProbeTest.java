// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import dev.kinherd.app.node.NodeProtocol;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.io.File;
import java.nio.file.Files;
import java.security.MessageDigest;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import static org.junit.Assert.*;

public class ProbeTest {

    private static final String PIXEL_CPUINFO =
            "processor\t: 0\nBogoMIPS\t: 49.15\nFeatures\t: fp asimd evtstrm aes pmull sha1 sha2 crc32 atomics fphp asimdhp cpuid asimdrdm lrcpc dcpop asimddp\n"
            + "CPU implementer\t: 0x41\nCPU architecture: 8\nCPU variant\t: 0x2\nCPU part\t: 0xd05\nCPU revision\t: 0\n\n"
            + "processor\t: 1\nFeatures\t: fp asimd fphp asimdhp asimddp\nCPU implementer\t: 0x41\nCPU part\t: 0xd05\n\n"
            + "processor\t: 2\nFeatures\t: fp asimd fphp asimdhp asimddp\nCPU implementer\t: 0x41\nCPU part\t: 0xd41\n\n"
            + "processor\t: 3\nFeatures\t: fp asimd fphp asimdhp asimddp i8mm\nCPU implementer\t: 0x41\nCPU part\t: 0xd44\n\nHardware\t: Tensor G2\n";

    @Test public void cpuinfoIsaNamesAndClusters() {
        List<CpuInfo.Core> cores = CpuInfo.parse(PIXEL_CPUINFO);
        assertEquals(4, cores.size());
        assertEquals(Arrays.asList("neon", "fp16", "dotprod"), CpuInfo.isa(cores)); // i8mm only on one core
        assertEquals("Cortex-A55", CpuInfo.name(cores.get(0).implementer, cores.get(0).part));
        assertEquals("ARM", CpuInfo.vendor("0x41"));
        assertEquals("Qualcomm part 0x999", CpuInfo.name("0x51", "0x999"));
        cores.get(0).maxMHz = 1800; cores.get(1).maxMHz = 1800; cores.get(2).maxMHz = 2350; cores.get(3).maxMHz = 2850;
        List<CpuInfo.Cluster> cl = CpuInfo.clusters(cores);
        assertEquals(3, cl.size());
        assertEquals("Cortex-X1", cl.get(0).model);
        assertEquals(2, cl.get(2).threads);
    }

    @Test public void armv7GlobalFeatures() {
        List<CpuInfo.Core> cores = CpuInfo.parse("processor\t: 0\nCPU implementer\t: 0x41\nCPU part\t: 0xd03\n\nprocessor\t: 1\n"
                + "CPU implementer\t: 0x41\nCPU part\t: 0xd03\n\nFeatures\t: half thumb fastmult vfp edsp neon vfpv3 tls vfpv4 idiva idivt\n");
        assertEquals(Arrays.asList("neon"), CpuInfo.isa(cores));
        assertTrue(CpuInfo.clusters(cores).isEmpty()); // one undistinguished group
    }

    @Test public void cachePolicy() {
        long day = ProbeCache.DAY_MS, now = 10 * day;
        assertTrue(ProbeCache.due(0, false, null, now, "0.2", true));
        assertFalse(ProbeCache.due(0, false, null, now, "0.2", false));             // not allowed now
        assertFalse(ProbeCache.due(now - day / 2, true, "0.2", now, "0.2", true));   // fresh
        assertTrue(ProbeCache.due(now - day, true, "0.2", now, "0.2", true));        // a day old
        assertTrue(ProbeCache.due(now - 60_000, true, "0.1", now, "0.2", true));     // app updated
        assertFalse(ProbeCache.due(now - 60_000, false, "0.2", now, "0.2", true));   // skipped a minute ago
        assertTrue(ProbeCache.due(now - ProbeCache.RETRY_MS, false, "0.2", now, "0.2", true));
        assertTrue(ProbeCache.benchAllowed(true, false, 4000, false));
        assertTrue(ProbeCache.benchAllowed(false, true, 700, false));                // the TV
        assertFalse(ProbeCache.benchAllowed(false, false, 4000, false));             // phone on battery
        assertFalse(ProbeCache.benchAllowed(true, true, 200, false));                // low memory
        assertFalse(ProbeCache.benchAllowed(true, true, 4000, true));
        assertEquals("2026-11-24T15:00Z", ProbeCache.hour(1795532461000L));
        assertEquals("5.10.198", ProbeCache.kernelVersion("5.10.198-android13-4-00003-gdfb5"));
    }

    /** A fake backend whose invokes advance a fake clock by a fixed time. */
    private static final class Fake implements ProbeBench.Backend {
        final long[] now; final String name; final long invokeNs; final String failOn;
        final List<String> opened = new ArrayList<>();
        Fake(long[] now, String name, long invokeNs, String failOn) { this.now = now; this.name = name; this.invokeNs = invokeNs; this.failOn = failOn; }
        @Override public String name() { return name; }
        @Override public String runtime() { return "fake 1"; }
        @Override public int threads() { return 4; }
        @Override public ProbeBench.Session open(File model, int floatInputs) throws Exception {
            opened.add(model.getName());
            if (failOn != null && model.getName().contains(failOn)) throw new IllegalStateException("cannot compile /data/x/" + model.getName());
            now[0] += 5_000_000; // 5 ms load
            return new ProbeBench.Session() {
                @Override public void invoke() { now[0] += invokeNs; }
                @Override public void close() {}
            };
        }
    }

    @Test public void benchTimesEachModelAndReportsPartialFailures() throws Exception {
        long[] now = {0};
        ProbeBench pb = new ProbeBench(() -> now[0], 100, 50, 1000);
        Fake ok = new Fake(now, "litert-gpu", 2_000_000, "int8"), bad = new Fake(now, "litert-npu", 1_000_000, "aigw");
        JSONObject b = pb.run(Arrays.asList(ok, bad), new File("."), 20);
        JSONArray rts = b.getJSONArray("runtimes");
        JSONObject g = rts.getJSONObject(0);
        assertEquals("litert-gpu", g.getString("backend"));
        assertEquals("aigw-ref-cnn-v1", g.getString("refModel"));
        assertEquals(2.0, g.getDouble("refModelP50Ms"), 1e-9);
        assertEquals(7.0, g.getDouble("refModelLoadMs"), 1e-9);    // load + warm-up
        assertEquals(50, g.getInt("refModelRuns"));               // 100 ms slot / 2 ms
        assertEquals(ProbeBench.MATMUL_OPS / 2e-3 / 1e9, g.getDouble("fp32MatmulGflops"), 0.1);
        assertFalse(g.has("int8MatmulGops"));
        assertFalse(g.has("error"));
        JSONObject n = rts.getJSONObject(1);
        assertTrue(n.getString("error").startsWith("IllegalStateException: cannot compile"));
        assertFalse(n.getString("error").contains("/data/"));     // no paths
        String skipped = b.getJSONArray("skipped").toString();
        assertTrue(skipped, skipped.contains("litert-gpu: int8 matmul"));
        assertEquals(Arrays.asList(ProbeBench.REF_FILE, ProbeBench.FP32_FILE, ProbeBench.INT8_FILE), ok.opened);
    }

    @Test public void percentileIsNearestRank() {
        double[] v = {5, 1, 3, 2, 4};
        assertEquals(3, ProbeBench.percentile(v, 50), 0);
        assertEquals(5, ProbeBench.percentile(v, 95), 0);
        assertEquals(0, ProbeBench.percentile(new double[0], 50), 0);
    }

    @Test public void helloCarriesTheProbe() throws Exception {
        JSONObject p = new JSONObject().put("probeVersion", 1);
        JSONObject h = new JSONObject(NodeProtocol.hello("n", "0.2", new JSONArray(), new JSONObject(), null, p));
        assertEquals(1, h.getJSONObject("probe").getInt("probeVersion"));
        assertFalse(new JSONObject(NodeProtocol.hello("n", "0.2", new JSONArray(), new JSONObject(), null)).has("probe"));
    }

    /** The assets must stay byte-identical to node-linux/internal/runtime/refmodel.go's output. */
    @Test public void referenceModelsAreTheLinuxNodes() throws Exception {
        String[][] want = {
                {ProbeBench.REF_FILE, "bbc52a05f84eb37b1e0bd52be925e5b48e323f10bbb140c80069cc27c67fb497"},
                {ProbeBench.FP32_FILE, "2956d3dd0b6c6039f8813549051986946ddc2f4d99d502b8c101c3840995059a"},
                {ProbeBench.INT8_FILE, "ff2f48cd75f721acf936395c88567b871c41a3c3d1b8a60e31c34ceb4bdb7063"}};
        for (String[] w : want) {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(Files.readAllBytes(new File("src/main/assets/refmodels", w[0]).toPath()));
            StringBuilder sb = new StringBuilder();
            for (byte x : d) sb.append(String.format("%02x", x));
            assertEquals(w[0], w[1], sb.toString());
        }
    }
}
