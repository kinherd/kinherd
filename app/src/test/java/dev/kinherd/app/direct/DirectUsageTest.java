// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.direct;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;

/** directUsage batching: 50 items or the 10 s tick, chunks of at most 50, and nothing lost across restarts or outages. */
public class DirectUsageTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();
    final AtomicLong now = new AtomicLong(1_767_225_600_000L);
    final List<String> frames = new ArrayList<>();
    final AtomicBoolean up = new AtomicBoolean(true);

    DirectUsage usage(File f) {
        DirectUsage u = new DirectUsage(f, now::get);
        u.setSender(fr -> { if (!up.get()) return false; frames.add(fr); return true; });
        return u;
    }

    static void add(DirectUsage u, int i) { u.record(String.format("%032x", i), "7", "clip", 200, 40, 1000, null); }

    static int items(String frame) throws Exception { return new JSONObject(frame).getJSONArray("items").length(); }

    @Test public void fiftyItemsSendAtOnceTheRestOnTheTick() throws Exception {
        DirectUsage u = usage(null);
        for (int i = 0; i < 49; i++) add(u, i);
        assertTrue(frames.isEmpty());
        add(u, 49);
        assertEquals(1, frames.size());
        assertEquals(50, items(frames.get(0)));
        add(u, 50);
        assertEquals(1, frames.size());
        u.tick();
        assertEquals(2, frames.size());
        assertEquals(1, items(frames.get(1)));
        assertEquals(0, u.pending());
        u.tick();
        assertEquals(2, frames.size());                   // nothing to send, no empty frame
    }

    @Test public void outageKeepsItemsAndAResendIsChunked() throws Exception {
        DirectUsage u = usage(null);
        up.set(false);
        for (int i = 0; i < 120; i++) add(u, i);
        u.tick();
        assertEquals(120, u.pending());
        up.set(true);
        u.tick();
        assertEquals(3, frames.size());
        assertEquals(50, items(frames.get(0)));
        assertEquals(20, items(frames.get(2)));
        assertEquals(0, u.pending());
    }

    @Test public void unsentItemsSurviveARestart() throws Exception {
        File f = new File(tmp.getRoot(), "direct-usage.json");
        up.set(false);
        DirectUsage u = usage(f);
        for (int i = 0; i < 7; i++) add(u, i);
        assertTrue(f.isFile());
        assertEquals(7, new JSONArray(new String(java.nio.file.Files.readAllBytes(f.toPath()))).length());

        up.set(true);
        DirectUsage after = usage(f);                    // a new process
        assertEquals(7, after.pending());
        after.tick();
        assertEquals(7, items(frames.get(0)));
        assertEquals(String.format("%032x", 0), new JSONObject(frames.get(0)).getJSONArray("items").getJSONObject(0).getString("jti"));
        assertEquals(0, usage(f).pending());             // the sent batch is gone from disk too
    }

    @Test public void boundedAndToleratesAGarbledFile() throws Exception {
        File f = new File(tmp.getRoot(), "u.json");
        java.nio.file.Files.write(f.toPath(), "not json".getBytes());
        DirectUsage u = usage(f);
        assertEquals(0, u.pending());
        up.set(false);
        for (int i = 0; i < DirectUsage.MAX_PENDING + 10; i++) add(u, i);
        assertEquals(DirectUsage.MAX_PENDING, u.pending());
    }

    @Test public void itemsCarryTheUseSequence() throws Exception {
        DirectUsage u = usage(null);
        u.record("ab".repeat(16), 2, "7", "clip", 200, 40, 1000, "192.168.100.78");
        add(u, 1);
        u.tick();
        org.json.JSONArray items = new JSONObject(frames.get(0)).getJSONArray("items");
        assertEquals(2, items.getJSONObject(0).getInt("seq"));
        assertEquals(1, items.getJSONObject(1).getInt("seq"));
    }
}
