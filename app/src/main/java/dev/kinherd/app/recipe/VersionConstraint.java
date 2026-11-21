// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import java.util.ArrayList;
import java.util.List;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * A version constraint from a recipe's {@code match.os}: comma-separated comparisons that must all hold, e.g.
 * {@code ">=14"}, {@code ">=14,<16"}, {@code "=14"}, {@code "14"}, {@code "!=15"}, {@code "^14"} (same major),
 * {@code "~14.1"} (same major.minor). The same semantics as the hub's {@code recipe.ParseConstraint}: {@code =14}
 * matches 14, 14.0 and 14.1 (a shorter version on the right is a prefix).
 */
public final class VersionConstraint {
    private static final Pattern VERSION = Pattern.compile("[0-9]+(\\.[0-9]+){0,3}");
    private static final Pattern FIND = Pattern.compile("[0-9]+(\\.[0-9]+)*");
    private static final String[] OPS = {">=", "<=", "==", "!=", ">", "<", "=", "^", "~"};

    private final List<String> ops = new ArrayList<>();
    private final List<int[]> versions = new ArrayList<>();
    private final String text;

    private VersionConstraint(String text) { this.text = text; }

    public static VersionConstraint parse(String s) {
        if (s == null) throw new IllegalArgumentException("empty constraint");
        VersionConstraint c = new VersionConstraint(s.trim());
        for (String raw : s.split(",", -1)) {
            String part = raw.trim();
            if (part.isEmpty()) throw new IllegalArgumentException("\"" + s + "\": empty comparison");
            String op = "=";
            for (String o : OPS) if (part.startsWith(o)) { op = o; part = part.substring(o.length()).trim(); break; }
            if (op.equals("==")) op = "=";
            if (part.startsWith("v")) part = part.substring(1);
            if (!VERSION.matcher(part).matches()) throw new IllegalArgumentException("\"" + s + "\": \"" + part + "\" is not a version such as 14 or 6.1.2");
            c.ops.add(op);
            c.versions.add(ints(part));
        }
        return c;
    }

    private static int[] ints(String v) {
        String[] p = v.split("\\.");
        int[] out = new int[p.length];
        for (int i = 0; i < p.length; i++) out[i] = Integer.parseInt(p[i]);
        return out;
    }

    private static int compare(int[] a, int[] b) {
        for (int i = 0; i < a.length || i < b.length; i++) {
            int x = i < a.length ? a[i] : 0, y = i < b.length ? b[i] : 0;
            if (x != y) return x < y ? -1 : 1;
        }
        return 0;
    }

    private static int[] prefix(int[] v, int n) {
        int[] out = new int[Math.min(v.length, n)];
        System.arraycopy(v, 0, out, 0, out.length);
        return out;
    }

    /** Whether {@code version} (the first dotted number in it, e.g. "14" of "Android 14") satisfies every comparison. */
    public boolean allows(String version) {
        if (version == null) return false;
        Matcher m = FIND.matcher(version);
        if (!m.find() || !VERSION.matcher(m.group()).matches()) return false;
        int[] v = ints(m.group());
        for (int i = 0; i < ops.size(); i++) {
            int[] x = versions.get(i);
            int r = compare(v, x);
            boolean samePrefix = compare(prefix(v, x.length), x) == 0;
            boolean ok;
            switch (ops.get(i)) {
                case ">=": ok = r >= 0; break;
                case "<=": ok = r <= 0 || samePrefix; break;
                case ">": ok = r > 0 && !samePrefix; break;
                case "<": ok = r < 0; break;
                case "=": ok = samePrefix; break;
                case "!=": ok = !samePrefix; break;
                case "^": ok = r >= 0 && v[0] == x[0]; break;
                case "~": { int n = Math.min(x.length, 2); ok = r >= 0 && compare(prefix(v, n), prefix(x, n)) == 0; break; }
                default: ok = false;
            }
            if (!ok) return false;
        }
        return true;
    }

    @Override public String toString() { return text; }
}
