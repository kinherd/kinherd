// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import android.graphics.Bitmap;

import dev.kinherd.app.api.GatewayApiTest;
import dev.kinherd.app.model.ModelPackage;
import dev.kinherd.app.runtime.ModelRunner;
import dev.kinherd.app.runtime.RunResult;
import dev.kinherd.app.runtime.RunnerSelector;
import dev.kinherd.app.sched.ModelScheduler;
import dev.kinherd.app.sched.ModelStatus;
import dev.kinherd.app.sched.RunStats;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

public class BenchmarkTrackerTest {
    static final long H = 60 * 60_000L;

    static RunStats loaded(String id, String backend, List<String> skipped, double... ms) {
        return new RunStats(id, "1", ModelStatus.State.LOADED, backend, null, 1, skipped, ms);
    }

    @Test public void percentilesAreNearestRank() {
        RunStats s = loaded("m", "gpu", List.of(), 5, 1, 4, 2, 3, 100, 6, 7, 8, 9);
        assertEquals(10, s.count());
        assertEquals(5.0, s.percentile(50), 0);
        assertEquals(100.0, s.percentile(95), 0);
        assertEquals(1.0, s.percentile(0), 0);
        assertTrue(Double.isNaN(loaded("m", "gpu", List.of()).percentile(50)));
        assertEquals(12.3, loaded("m", "gpu", List.of(), 12.34).percentile(50), 0);
    }

    @Test public void reportsWorksTweaksAndFails() throws Exception {
        BenchmarkTracker t = new BenchmarkTracker();
        JSONArray r = t.due(List.of(
                loaded("clip", "litert-gpu", List.of(), 10, 11, 12, 13, 14),
                loaded("pets", "xnnpack-cpu", List.of("npu: NNAPI delegate failed"), 3, 3, 3, 3, 9),
                loaded("few", "gpu", List.of(), 1, 2),
                new RunStats("yolo", "2", ModelStatus.State.ERROR, null, "no accelerator could load yolo (gpu: …)", 0, List.of(), new double[0]),
                new RunStats("idle", "1", ModelStatus.State.UNLOADED, null, null, 0, List.of(), new double[0])), 0, false);
        assertEquals(3, r.length());
        JSONObject clip = r.getJSONObject(0);
        assertEquals("clip", clip.getString("model"));
        assertEquals("1", clip.getString("version"));
        assertEquals("litert-gpu", clip.getString("backend"));
        assertEquals("works", clip.getString("status"));
        assertEquals(12.0, clip.getDouble("p50ms"), 0);
        assertEquals(14.0, clip.getDouble("p95ms"), 0);
        assertEquals("", clip.getString("notes"));
        JSONObject pets = r.getJSONObject(1);
        assertEquals("tweaks", pets.getString("status"));
        assertTrue(pets.getString("notes").contains("NNAPI delegate failed"));
        JSONObject yolo = r.getJSONObject(2);
        assertEquals("fails", yolo.getString("status"));
        assertTrue(yolo.isNull("p50ms"));
        assertTrue(yolo.getString("notes").startsWith("no accelerator could load yolo"));
    }

    @Test public void atMostEverySixHoursPerModelUnlessAskedOrRecovered() throws Exception {
        BenchmarkTracker t = new BenchmarkTracker();
        List<RunStats> ok = List.of(loaded("clip", "gpu", List.of(), 1, 2, 3, 4, 5));
        assertEquals(1, t.due(ok, 0, false).length());
        assertEquals(0, t.due(ok, 6 * H - 1, false).length());
        assertEquals(1, t.due(ok, 6 * H - 1, true).length());              // on demand
        assertEquals(0, t.due(ok, 6 * H, false).length());                 // the on-demand send counts
        assertEquals(1, t.due(ok, 12 * H, false).length());

        List<RunStats> failing = List.of(new RunStats("yolo", "1", ModelStatus.State.ERROR, null, "boom", 0, List.of(), new double[0]));
        assertEquals(1, t.due(failing, 0, false).length());
        assertEquals(0, t.due(failing, H, false).length());
        assertEquals(1, t.due(List.of(loaded("yolo", "cpu", List.of(), 1, 1, 1, 1, 1)), 2 * H, false).length()); // fails → works
    }

    @Test public void schedulerKeepsRecentRunTimesPerBackend() throws Exception {
        Map<String, ModelPackage> pk = new LinkedHashMap<>();
        pk.put("clip", GatewayApiTest.pkg("clip", true));
        RunnerSelector sel = new RunnerSelector((p, acc) -> new ModelRunner() {
            @Override public void load() {}
            @Override public RunResult run(Bitmap b) { return RunResult.embedding(new float[]{1f}); }
            @Override public void unload() {}
            @Override public String backend() { return "fake-gpu"; }
        });
        ModelScheduler s = new ModelScheduler(pk, sel, new ModelScheduler.Options(4, 0, 1000), () -> 0L, b -> {}, (i, m) -> {});
        try {
            assertEquals(0, s.runStats("clip").count());
            for (int i = 0; i < ModelScheduler.RECENT_RUNS + 6; i++) s.submit("clip", null).get();
            RunStats st = s.runStats("clip");
            assertEquals(ModelScheduler.RECENT_RUNS, st.count());           // a ring: the oldest fall out
            assertEquals("fake-gpu", st.backend);
            assertEquals(1, st.loads);
            assertTrue(st.skipped.isEmpty());
            assertEquals(ModelStatus.State.LOADED, st.state);
            assertEquals(null, s.runStats("nope"));
            JSONArray due = new BenchmarkTracker().due(List.of(st), 0, false);
            assertEquals("works", due.getJSONObject(0).getString("status"));
        } finally {
            s.shutdown();
        }
    }
}
