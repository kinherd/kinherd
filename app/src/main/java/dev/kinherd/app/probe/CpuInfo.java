// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;

/**
 * {@code /proc/cpuinfo} parsing for the device probe, as the Linux node does it (docs/DEVICE_PROBE.md, {@code cpu}):
 * the ARM ISA vocabulary, core names from implementer + part, and clusters of identical cores (fastest first).
 * Pure Java so it is unit-tested on the JVM.
 */
public final class CpuInfo {
    private CpuInfo() {}

    /** One {@code processor} block. */
    public static final class Core {
        public int proc = -1;
        public String implementer = "", part = "";
        public Set<String> features = new HashSet<>();
        public int maxMHz;
    }

    /** ARM hwcap(s) → vocabulary name, in the vocabulary's order. */
    private static final String[][] ARM_ISA = {
            {"neon", "asimd", "neon"}, {"fp16", "asimdhp"}, {"dotprod", "asimddp"}, {"i8mm", "i8mm"}, {"bf16", "bf16"},
            {"fhm", "asimdfhm"}, {"sve", "sve"}, {"sve2", "sve2"}, {"sme", "sme"}, {"sme2", "sme2"}};

    private static final Map<String, String> PARTS = new HashMap<>();
    private static final Map<String, String> VENDORS = new HashMap<>();
    static {
        String[] p = {
                "0x41/0xd03", "Cortex-A53", "0x41/0xd04", "Cortex-A35", "0x41/0xd05", "Cortex-A55", "0x41/0xd07", "Cortex-A57",
                "0x41/0xd08", "Cortex-A72", "0x41/0xd09", "Cortex-A73", "0x41/0xd0a", "Cortex-A75", "0x41/0xd0b", "Cortex-A76",
                "0x41/0xd0c", "Neoverse-N1", "0x41/0xd0d", "Cortex-A77", "0x41/0xd40", "Neoverse-V1", "0x41/0xd41", "Cortex-A78",
                "0x41/0xd44", "Cortex-X1", "0x41/0xd46", "Cortex-A510", "0x41/0xd47", "Cortex-A710", "0x41/0xd48", "Cortex-X2",
                "0x41/0xd49", "Neoverse-N2", "0x41/0xd4b", "Cortex-A78C", "0x41/0xd4d", "Cortex-A715", "0x41/0xd4e", "Cortex-X3",
                "0x41/0xd4f", "Neoverse-V2", "0x41/0xd80", "Cortex-A520", "0x41/0xd81", "Cortex-A720", "0x41/0xd82", "Cortex-X4",
                "0x41/0xd87", "Cortex-A725", "0x41/0xd85", "Cortex-X925", "0x41/0xc07", "Cortex-A7", "0x41/0xc0d", "Cortex-A12",
                "0x41/0xc0f", "Cortex-A15", "0x41/0xc0e", "Cortex-A17", "0x41/0xc09", "Cortex-A9", "0x51/0x001", "Qualcomm Oryon"};
        for (int i = 0; i < p.length; i += 2) PARTS.put(p[i], p[i + 1]);
        String[] v = {"0x41", "ARM", "0x42", "Broadcom", "0x43", "Cavium", "0x48", "HiSilicon", "0x4e", "NVIDIA", "0x51", "Qualcomm",
                "0x53", "Samsung", "0x61", "Apple", "0x6d", "Microsoft", "0xc0", "Ampere"};
        for (int i = 0; i < v.length; i += 2) VENDORS.put(v[i], v[i + 1]);
    }

    /** The processor blocks of {@code text}; a global {@code Features} line (armv7) applies to every core. */
    public static List<Core> parse(String text) {
        List<Core> out = new ArrayList<>();
        Set<String> global = null;
        Core cur = null;
        for (String line : text.split("\n")) {
            if (line.trim().isEmpty()) { cur = null; continue; } // a Features line after the blocks is global (armv7)
            int c = line.indexOf(':');
            if (c < 0) continue;
            String k = line.substring(0, c).trim().toLowerCase(Locale.ROOT), val = line.substring(c + 1).trim();
            switch (k) {
                case "processor":
                    cur = new Core();
                    try { cur.proc = Integer.parseInt(val); } catch (NumberFormatException e) { cur.proc = out.size(); }
                    out.add(cur);
                    break;
                case "features":
                    Set<String> f = new HashSet<>(java.util.Arrays.asList(val.toLowerCase(Locale.ROOT).split("\\s+")));
                    if (cur != null) cur.features = f; else global = f;
                    break;
                case "cpu implementer": if (cur != null) cur.implementer = val.toLowerCase(Locale.ROOT); break;
                case "cpu part": if (cur != null) cur.part = val.toLowerCase(Locale.ROOT); break;
                default: break;
            }
        }
        if (global != null) for (Core co : out) if (co.features.isEmpty()) co.features = global;
        return out;
    }

    /** ISA names every core has, in vocabulary order. */
    public static List<String> isa(List<Core> cores) {
        List<String> out = new ArrayList<>();
        if (cores.isEmpty()) return out;
        for (String[] e : ARM_ISA) {
            boolean all = true;
            for (Core c : cores) {
                boolean any = false;
                for (int i = 1; i < e.length; i++) any |= c.features.contains(e[i]);
                all &= any;
            }
            if (all) out.add(e[0]);
        }
        return out;
    }

    public static String vendor(String implementer) { return VENDORS.get(implementer); }

    /** Core name ({@code Cortex-A76}), else {@code <vendor> part 0x…}, else "". */
    public static String name(String implementer, String part) {
        String n = PARTS.get(implementer + "/" + part);
        if (n != null) return n;
        if (implementer.isEmpty() && part.isEmpty()) return "";
        String v = VENDORS.get(implementer);
        return (v == null ? "implementer " + implementer : v) + " part " + part;
    }

    /** One cluster: identical cores. */
    public static final class Cluster {
        public final String model; public final int maxMHz; public int threads;
        Cluster(String model, int maxMHz) { this.model = model; this.maxMHz = maxMHz; }
    }

    /** Groups of identical (name, max MHz) cores, fastest first; empty when there is only one undistinguished group. */
    public static List<Cluster> clusters(List<Core> cores) {
        Map<String, Cluster> g = new LinkedHashMap<>();
        for (Core c : cores) {
            String m = name(c.implementer, c.part);
            g.computeIfAbsent(m + "\0" + c.maxMHz, k -> new Cluster(m, c.maxMHz)).threads++;
        }
        List<Cluster> out = new ArrayList<>(g.values());
        if (out.size() == 1 && out.get(0).maxMHz == 0) return Collections.emptyList();
        out.sort((a, b) -> Integer.compare(b.maxMHz, a.maxMHz));
        return out;
    }
}
