// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.model;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.regex.Pattern;

/**
 * A chat engine's CPU mask ({@code llm.cpuMask}): {@code "4-7"}, {@code "6,7"} or {@code "0-1,4-7"}, CPUs 0..63 in
 * ascending order without repeats. The native engine parses it again with the same rules.
 */
public final class CpuMask {
    private static final Pattern SHAPE = Pattern.compile("\\d{1,2}(-\\d{1,2})?(,\\d{1,2}(-\\d{1,2})?)*");

    private CpuMask() {}

    /** The mask's CPUs in order, or null when {@code s} is not a valid mask. */
    public static List<Integer> cpus(String s) {
        if (s == null || s.length() > 64 || !SHAPE.matcher(s).matches()) return null;
        List<Integer> out = new ArrayList<>();
        for (String part : s.split(",")) {
            String[] ab = part.split("-");
            int a = Integer.parseInt(ab[0]), b = ab.length == 2 ? Integer.parseInt(ab[1]) : a;
            if (a > 63 || b > 63 || (ab.length == 2 && b <= a)) return null;
            if (!out.isEmpty() && a <= out.get(out.size() - 1)) return null;
            for (int c = a; c <= b; c++) out.add(c);
        }
        return Collections.unmodifiableList(out);
    }
}
