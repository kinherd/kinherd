// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;

import org.junit.Test;

public class FormattersTest {
    @Test public void userCodeIsGroupedAndUpperCase() {
        assertEquals("K7TQ-3MZA", Formatters.userCode("k7tq3mza"));
        assertEquals("K7TQ-3MZA", Formatters.userCode("K7TQ-3MZA"));
        assertEquals("ABC123", Formatters.userCode("abc 123"));
        assertEquals("", Formatters.userCode(null));
    }

    @Test public void hashesShortenAndGroup() {
        String h = "9b1f3c2a7d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8";
        assertEquals("9b1f3c2a…b5c6d7e8", Formatters.shortHash(h));
        assertEquals("abcd", Formatters.shortHash("ABCD"));
        assertEquals("3f2a 91c0 7b", Formatters.groupHex("3F:2A:91:C0:7B"));
    }

    @Test public void latency() {
        assertEquals("8.4\u00A0ms", Formatters.latency(8.4));
        assertEquals("120\u00A0ms", Formatters.latency(120.2));
        assertEquals("1.25\u00A0s", Formatters.latency(1250));
        assertNull(Formatters.latency(Double.NaN));
    }

    @Test public void durationsAndCountdown() {
        assertEquals("45\u00A0s", Formatters.duration(45));
        assertEquals("3\u00A0min", Formatters.duration(200));
        assertEquals("2\u00A0h 5\u00A0min", Formatters.duration(2 * 3600 + 5 * 60));
        assertEquals("1\u00A0d", Formatters.duration(86400));
        assertEquals("14:32", Formatters.countdown(14 * 60_000 + 31_500));
        assertEquals("0:00", Formatters.countdown(-5));
        assertEquals("1:00:00", Formatters.countdown(3_600_000));
    }

    @Test public void memoryAndCounts() {
        assertEquals("8\u00A0GB", Formatters.memory(8192));
        assertEquals("1.5\u00A0GB", Formatters.memory(1536));
        assertEquals("512\u00A0MB", Formatters.memory(512));
        assertEquals("1.2k", Formatters.count(1234));
        assertEquals("34k", Formatters.count(34_000));
        assertEquals("999", Formatters.count(999));
    }

    @Test public void hosts() {
        assertEquals("ai.example.com", Formatters.host("wss://ai.example.com/v1/nodes/connect"));
        assertEquals("10.0.0.2:9443", Formatters.host("https://10.0.0.2:9443"));
        assertEquals("not a url", Formatters.host("not a url"));
    }

    @Test public void acceleratorChips() {
        assertEquals(Formatters.Accelerator.GPU, Formatters.accelerator("litert-gpu"));
        assertEquals(Formatters.Accelerator.NPU, Formatters.accelerator("litert-npu"));
        assertEquals(Formatters.Accelerator.NPU, Formatters.accelerator("nnapi:mtk-mdla_shim"));
        assertEquals(Formatters.Accelerator.CPU, Formatters.accelerator("interpreter-xnnpack"));
        assertEquals(Formatters.Accelerator.CPU, Formatters.accelerator("litert-cpu"));
        assertEquals(Formatters.Accelerator.UNKNOWN, Formatters.accelerator(null));
    }

    @Test public void share() {
        assertNull(Formatters.share(0, 0));
        assertEquals("0%", Formatters.share(0, 10));
        assertEquals("<1%", Formatters.share(1, 1000));
        assertEquals("37%", Formatters.share(37, 100));
        assertEquals(">99%", Formatters.share(999, 1000));
        assertEquals("100%", Formatters.share(5, 5));
        assertEquals("100%", Formatters.share(9, 5)); // clamped
    }

    @Test public void urlForDisplay() {
        String d = Formatters.urlForDisplay("https://hub.example.com/admin/pair");
        assertEquals("https://hub.example.com/admin/pair", d.replace("\u2060", "").replace("\u200B", ""));
        assertEquals("https://hub\u2060.\u2060example\u2060.\u2060com\u200B/admin\u200B/pair", d);
        assertEquals("http://h\u2060:\u20609443", Formatters.urlForDisplay("http://h:9443"));
        assertEquals("", Formatters.urlForDisplay(null));
    }
}
