// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.recipe;

import java.util.Locale;

/**
 * A benchmark expectation from {@code verify.benchmark.expect}, e.g. {@code "<40"}, {@code "<=2000"}, {@code ">0.9"}
 * (an optional {@code "ms"} suffix is tolerated). The comparison is against the measured value.
 */
public final class Expectation {
    public final String op;
    public final double limit;

    private Expectation(String op, double limit) { this.op = op; this.limit = limit; }

    public static Expectation parse(String s) {
        if (s == null) throw new IllegalArgumentException("empty expectation");
        String v = s.trim();
        if (v.toLowerCase(Locale.ROOT).endsWith("ms")) v = v.substring(0, v.length() - 2).trim();
        for (String op : new String[]{"<=", ">=", "<", ">"}) {
            if (!v.startsWith(op)) continue;
            String num = v.substring(op.length()).trim();
            double d;
            try { d = Double.parseDouble(num); } catch (NumberFormatException e) { d = Double.NaN; }
            if (Double.isNaN(d) || Double.isInfinite(d) || num.isEmpty())
                throw new IllegalArgumentException("\"" + s + "\": the number after " + op + " is invalid");
            return new Expectation(op, d);
        }
        throw new IllegalArgumentException("\"" + s + "\": want <N, <=N, >N or >=N");
    }

    public boolean holds(double value) {
        if (Double.isNaN(value)) return false;
        switch (op) {
            case "<": return value < limit;
            case "<=": return value <= limit;
            case ">": return value > limit;
            default: return value >= limit;
        }
    }

    @Override public String toString() {
        return op + (limit == Math.rint(limit) ? String.valueOf((long) limit) : String.valueOf(limit));
    }
}
