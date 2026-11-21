// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import org.json.JSONObject;

/**
 * When the probe's benchmark is re-run, and the latest probe the hub link sends in {@code hello}. The cheap facts are
 * collected at every start; the benchmark result is cached and re-run at most daily, on an app update, or (an hour
 * after a probe whose benchmark had to be skipped) when conditions allow it. Pure Java: unit-tested.
 */
public final class ProbeCache {
    private ProbeCache() {}

    public static final long DAY_MS = 24L * 3600_000L, RETRY_MS = 3600_000L;

    private static volatile JSONObject latest;

    /** The probe for {@code hello}, or null before the first one is ready. */
    public static JSONObject latest() { return latest; }

    public static void set(JSONObject p) { latest = p; }

    /**
     * Whether to benchmark now. {@code cachedAtMs} &lt;= 0: no cached benchmark (or a skipped one at that time when
     * {@code cachedHadBench} is false); {@code allowedNow}: on charger or a TV, and enough free memory.
     */
    public static boolean due(long cachedAtMs, boolean cachedHadBench, String cachedVersion, long nowMs, String version, boolean allowedNow) {
        if (!allowedNow) return false;
        if (cachedAtMs <= 0 || cachedVersion == null || !cachedVersion.equals(version)) return true;
        long age = nowMs - cachedAtMs;
        if (age < 0) return true; // clock went back
        return cachedHadBench ? age >= DAY_MS : age >= RETRY_MS;
    }

    /** Benchmarks run only on a charger or a TV, and never when memory is short (the TV has ~700 MB free). */
    public static boolean benchAllowed(boolean charging, boolean tv, long availMB, boolean lowMemory) {
        return (charging || tv) && !lowMemory && availMB >= MIN_AVAIL_MB;
    }

    public static final long MIN_AVAIL_MB = 350;

    /** {@code YYYY-MM-DDTHH:00Z}: the probe's time, truncated to the hour. */
    public static String hour(long ms) {
        java.text.SimpleDateFormat f = new java.text.SimpleDateFormat("yyyy-MM-dd'T'HH':00Z'", java.util.Locale.ROOT);
        f.setTimeZone(java.util.TimeZone.getTimeZone("UTC"));
        return f.format(new java.util.Date(ms));
    }

    /** Numeric prefix of a kernel release ({@code 5.10.198-android13-…} → {@code 5.10.198}). */
    public static String kernelVersion(String release) {
        if (release == null) return "";
        java.util.regex.Matcher m = java.util.regex.Pattern.compile("^\\d+(\\.\\d+)*").matcher(release);
        return m.find() ? m.group() : "";
    }
}
