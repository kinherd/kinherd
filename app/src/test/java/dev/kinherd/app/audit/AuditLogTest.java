// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.audit;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

import org.json.JSONObject;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

import java.io.File;
import java.nio.file.Files;
import java.time.Instant;
import java.util.List;

public class AuditLogTest {
    @Rule public TemporaryFolder tmp = new TemporaryFolder();

    @Test public void formatsJsonLine() throws Exception {
        String s = AuditLog.toJson(new AuditLog.Entry("mac", "192.168.1.2", "POST", "/v1/models/clip/run", "clip", 200, 1500, 123_456),
                Instant.parse("2026-11-18T10:00:00Z"));
        JSONObject o = new JSONObject(s);
        assertEquals("2026-11-18T10:00:00Z", o.getString("time"));
        assertEquals("mac", o.getString("client"));
        assertEquals(200, o.getInt("status"));
        assertEquals(123_456, o.getLong("bytes"));
        assertEquals(9, o.length());
        assertTrue(new JSONObject(AuditLog.toJson(new AuditLog.Entry(null, "1.2.3.4", "GET", "/x", null, 401, 0, 0), Instant.EPOCH)).isNull("client"));
    }

    @Test public void appendsAndRotates() throws Exception {
        File dir = tmp.getRoot();
        AuditLog.Sink sink = AuditLog.file(dir, 300);
        for (int i = 0; i < 5; i++) sink.record(new AuditLog.Entry("mac", "10.0.0.2", "GET", "/health", null, 200, i, 0));
        File cur = new File(dir, "audit.jsonl"), old = new File(dir, "audit.jsonl.1");
        assertTrue(old.isFile());
        List<String> lines = Files.readAllLines(cur.toPath());
        assertTrue(lines.size() >= 1);
        for (String l : lines) new JSONObject(l); // every line parses
    }
}
