// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import java.net.URI;
import java.util.Locale;

/**
 * Locale-neutral value formatting for the UI (codes, hashes, durations, sizes). Pure Java: no Android types, so the
 * mapping is unit tested. Words ("connected", "expires in") come from string resources, never from here.
 */
public final class Formatters {
    private Formatters() {}

    /** Non-breaking space between a number and its unit. */
    static final String NB = "\u00A0";

    /** "k7tq3mza" → "K7TQ-3MZA": upper case, a dash in the middle of 8-character codes, otherwise unchanged. */
    public static String userCode(String code) {
        if (code == null) return "";
        String c = code.replaceAll("[\\s-]", "").toUpperCase(Locale.ROOT);
        return c.length() == 8 ? c.substring(0, 4) + "-" + c.substring(4) : c;
    }

    /** A long hex digest shortened for display: first and last 8 characters, e.g. "3f2a91c0…7be4d102". */
    public static String shortHash(String hex) {
        if (hex == null || hex.isEmpty()) return "";
        String h = hex.replace(":", "").replace(" ", "").toLowerCase(Locale.ROOT);
        return h.length() <= 20 ? h : h.substring(0, 8) + "…" + h.substring(h.length() - 8);
    }

    /** Hex split into groups of four for reading aloud / comparing: "3f2a 91c0 7be4 …". */
    public static String groupHex(String hex) {
        if (hex == null) return "";
        String h = hex.replace(":", "").replace(" ", "").toLowerCase(Locale.ROOT);
        StringBuilder b = new StringBuilder();
        for (int i = 0; i < h.length(); i += 4) {
            if (i > 0) b.append(' ');
            b.append(h, i, Math.min(h.length(), i + 4));
        }
        return b.toString();
    }

    /** Milliseconds for latency labels: "8.4 ms", "120 ms", "1.25 s" (non-breaking spaces); null for NaN / negative (no samples). */
    public static String latency(double ms) {
        if (Double.isNaN(ms) || ms < 0) return null;
        if (ms < 100) return String.format(Locale.ROOT, "%.1f" + NB + "ms", ms);
        if (ms < 1000) return String.format(Locale.ROOT, "%.0f" + NB + "ms", ms);
        return String.format(Locale.ROOT, "%.2f" + NB + "s", ms / 1000.0);
    }

    /** Compact duration: "45 s", "3 min", "2 h 5 min", "3 d 4 h" (non-breaking spaces: a unit never wraps alone). */
    public static String duration(long seconds) {
        long s = Math.max(0, seconds);
        if (s < 60) return s + NB + "s";
        long m = s / 60;
        if (m < 60) return m + NB + "min";
        long h = m / 60;
        if (h < 24) return h + NB + "h" + (m % 60 == 0 ? "" : " " + (m % 60) + NB + "min");
        long d = h / 24;
        return d + NB + "d" + (h % 24 == 0 ? "" : " " + (h % 24) + NB + "h");
    }

    /** Countdown "m:ss" (or "h:mm:ss"); never negative. */
    public static String countdown(long ms) {
        long s = Math.max(0, (ms + 999) / 1000);
        long h = s / 3600, m = (s % 3600) / 60, sec = s % 60;
        return h > 0 ? String.format(Locale.ROOT, "%d:%02d:%02d", h, m, sec) : String.format(Locale.ROOT, "%d:%02d", m, sec);
    }

    /** RAM in MB → "8 GB", "1.5 GB", "512 MB". */
    public static String memory(long mb) {
        if (mb <= 0) return "";
        if (mb < 1024) return mb + NB + "MB";
        double gb = mb / 1024.0;
        return Math.abs(gb - Math.round(gb)) < 0.05 ? Math.round(gb) + NB + "GB" : String.format(Locale.ROOT, "%.1f" + NB + "GB", gb);
    }

    /** Large counts: "999", "1.2k", "34k", "1.2M". */
    public static String count(long n) {
        if (n < 1000) return Long.toString(Math.max(0, n));
        if (n < 10_000) return String.format(Locale.ROOT, "%.1fk", n / 1000.0);
        if (n < 1_000_000) return (n / 1000) + "k";
        return String.format(Locale.ROOT, "%.1fM", n / 1_000_000.0);
    }

    /**
     * A URL laid out for reading on screen: the host never breaks (word joiners around its dots and hyphens) and a
     * long URL wraps before a "/" of its path instead ("https://hub.example.com" / "/admin/pair").
     */
    public static String urlForDisplay(String url) {
        if (url == null) return "";
        int scheme = url.indexOf("://");
        int hostStart = scheme < 0 ? 0 : scheme + 3;
        int pathStart = url.indexOf('/', hostStart);
        if (pathStart < 0) pathStart = url.length();
        StringBuilder b = new StringBuilder(url.length() + 16).append(url, 0, hostStart);
        for (int i = hostStart; i < pathStart; i++) {
            char c = url.charAt(i);
            if (c == '.' || c == '-' || c == ':') b.append(WJ).append(c).append(WJ); else b.append(c);
        }
        for (int i = pathStart; i < url.length(); i++) {
            char c = url.charAt(i);
            if (c == '/') b.append(ZWSP);
            b.append(c);
        }
        return b.toString();
    }

    static final char WJ = '\u2060', ZWSP = '\u200B';

    /** {@code part} as a share of {@code total}: "0%", "<1%", "37%", ">99%", "100%"; null when total is 0. */
    public static String share(long part, long total) {
        if (total <= 0) return null;
        long p = Math.max(0, Math.min(part, total));
        if (p == 0) return "0%";
        if (p == total) return "100%";
        double pct = p * 100.0 / total;
        if (pct < 1) return "<1%";
        if (pct > 99) return ">99%";
        return Math.round(pct) + "%";
    }

    /** "https://ai.example.com/v1/x" / "wss://h:9443/…" → "ai.example.com" / "h:9443"; the input when not a URL. */
    public static String host(String url) {
        if (url == null || url.isEmpty()) return "";
        try {
            URI u = new URI(url.trim());
            if (u.getHost() == null) return url;
            return u.getHost() + (u.getPort() > 0 && u.getPort() != 443 ? ":" + u.getPort() : "");
        } catch (Exception e) {
            return url;
        }
    }

    /** Hardware accelerator behind a runtime backend label. */
    public enum Accelerator { GPU, NPU, CPU, UNKNOWN }

    /**
     * Backend labels from the runners ("litert-gpu", "litert-npu", "nnapi:qti-dsp", "interpreter-xnnpack",
     * "litert-cpu", "cpu") → the accelerator chip. NNAPI counts as NPU: on these devices it targets the DSP / NPU.
     */
    public static Accelerator accelerator(String backend) {
        if (backend == null || backend.isEmpty()) return Accelerator.UNKNOWN;
        String b = backend.toLowerCase(Locale.ROOT);
        if (b.contains("gpu")) return Accelerator.GPU;
        if (b.contains("npu") || b.contains("nnapi") || b.contains("dsp") || b.contains("tpu")) return Accelerator.NPU;
        if (b.contains("cpu") || b.contains("xnnpack") || b.contains("interpreter")) return Accelerator.CPU;
        return Accelerator.UNKNOWN;
    }
}
