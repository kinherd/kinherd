// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.probe;

import android.app.ActivityManager;
import android.app.UiModeManager;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.pm.PackageManager;
import android.content.res.Configuration;
import android.os.BatteryManager;
import android.os.Build;
import android.os.Process;
import android.os.StatFs;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.List;

/**
 * The Android node's device probe (docs/DEVICE_PROBE.md, probeVersion 1), sent as the optional {@code probe} of
 * {@code hello}. Facts come from {@link Build}, {@code /proc} and sysfs, {@link ActivityManager}, {@link StatFs} and
 * the battery broadcast; no host name, serial, MAC/IP address, account or file path is collected. The benchmark
 * ({@link ProbeBench} over this flavor's {@link BenchBackends}) runs at low priority, only on a charger or a TV with
 * enough free memory, and is cached in {@code files/probe-bench.json} for a day (or until the app is updated).
 */
public final class DeviceProbe {
    private DeviceProbe() {}

    public static final String AGENT = "aigw-android";
    private static final String CACHE = "probe-bench.json";
    public static final double BUDGET_SEC = 20;

    /** Builds the probe from fresh facts and the cached benchmark (fast; call before the hub link starts). */
    public static void prepare(Context ctx, String appVersion) {
        try {
            JSONObject c = readCache(ctx);
            ProbeCache.set(collect(ctx, appVersion, c == null ? null : c.optJSONObject("bench"), c == null ? null : c.optJSONObject("compute"),
                    c != null && !c.has("bench") ? c.optString("warning", null) : null));
        } catch (Throwable ignored) { /* no probe: hello goes without one */ }
    }

    /**
     * Runs the benchmark when due (blocking: call on a background thread); returns true when a new probe was set, so
     * the caller can say hello again. One at a time: two would slow each other down.
     */
    public static synchronized boolean benchIfDue(Context ctx, String appVersion, java.util.function.Consumer<String> log) {
        try {
            JSONObject c = readCache(ctx);
            ActivityManager.MemoryInfo mi = memInfo(ctx);
            boolean tv = "tv".equals(chassis(ctx)), charging = charging(ctx);
            long avail = mi.availMem >> 20;
            boolean allowed = ProbeCache.benchAllowed(charging, tv, avail, mi.lowMemory);
            String paused = allowed ? dev.kinherd.app.lifecycle.ProtectionGate.NODE.backgroundWorkBlocked(60_000) : null;
            long now = System.currentTimeMillis();
            String build = build(ctx, appVersion);
            boolean due = ProbeCache.due(c == null ? 0 : c.optLong("atMs"), c != null && c.has("bench"), c == null ? null : c.optString("version"),
                    now, build, true);
            if (!due) return false;
            JSONObject entry = new JSONObject().put("atMs", now).put("version", build);
            if (!allowed || paused != null) {
                String w = "bench: skipped (" + (paused != null ? "paused by the owner protections: " + paused
                        : !(charging || tv) ? "not on a charger" : "low memory, " + avail + " MB available") + ")";
                entry.put("warning", w);
                if (c == null || !c.has("bench")) writeCache(ctx, entry); // keep an older real benchmark
                log.accept("probe: " + w);
                ProbeCache.set(collect(ctx, appVersion, c == null ? null : c.optJSONObject("bench"), c == null ? null : c.optJSONObject("compute"), w));
                return false; // sent with the next hello
            }
            // Low priority, but just above BACKGROUND: at BACKGROUND Android also moves the thread (and the runtime's
            // worker threads it spawns) to the background cpuset, i.e. the little cores, and the numbers drop ~3×.
            Process.setThreadPriority(Process.THREAD_PRIORITY_BACKGROUND - 1);
            File dir = extractModels(ctx);
            BenchBackends.discoverIfNeeded(new File(dir, ProbeBench.REF_FILE));
            int threads = Math.min(4, Runtime.getRuntime().availableProcessors());
            List<ProbeBench.Backend> backends = BenchBackends.list(ctx, threads);
            long t0 = System.nanoTime();
            JSONObject bench = ProbeBench.standard().run(backends, dir, BUDGET_SEC);
            bench.put("threads", Runtime.getRuntime().availableProcessors());
            if (memInfo(ctx).availMem >> 20 >= ProbeCache.MIN_AVAIL_MB) {
                bench.put("memCopyGBps", ProbeBench.memCopyGBps(32 << 20, 1, 3));
                bench.put("memCopyGBpsMT", ProbeBench.memCopyGBps(32 << 20, Math.max(1, threads), 3));
            }
            bench.put("elapsedSec", ProbeBench.round1((System.nanoTime() - t0) / 1e9));
            JSONObject compute = new JSONObject();
            BenchBackends.compute(compute, bench.optJSONArray("runtimes"));
            entry.put("bench", bench).put("compute", compute);
            writeCache(ctx, entry);
            ProbeCache.set(collect(ctx, appVersion, bench, compute, null));
            log.accept("probe: benchmark done in " + bench.optDouble("elapsedSec") + " s");
            return true;
        } catch (Throwable t) {
            log.accept("probe: benchmark failed: " + ProbeBench.describe(t));
            return false;
        }
    }

    /** The probe document; {@code bench}/{@code compute} from the cache (or null), {@code warning} added when set. */
    static JSONObject collect(Context ctx, String appVersion, JSONObject bench, JSONObject compute, String warning) throws JSONException {
        JSONArray warnings = new JSONArray();
        if (warning != null) warnings.put(warning);
        String arch = System.getProperty("os.arch", "");
        String kernel = System.getProperty("os.version", "");
        JSONObject p = new JSONObject().put("probeVersion", 1)
                .put("agent", new JSONObject().put("name", AGENT).put("version", appVersion))
                .put("takenAt", ProbeCache.hour(System.currentTimeMillis()));
        p.put("os", new JSONObject().put("family", "android").put("kernel", kernel).put("kernelVersion", ProbeCache.kernelVersion(kernel))
                .put("distroId", "android").put("distroVersionId", Build.VERSION.RELEASE)
                .put("distroName", "Android " + Build.VERSION.RELEASE + " (API " + Build.VERSION.SDK_INT + ")").put("arch", arch));
        JSONObject dev = new JSONObject().put("vendor", Build.MANUFACTURER).put("product", Build.MODEL).put("chassis", chassis(ctx));
        if (Build.VERSION.SDK_INT >= 31 && !Build.SOC_MODEL.isEmpty() && !Build.UNKNOWN.equals(Build.SOC_MODEL))
            dev.put("soc", Build.SOC_MODEL);
        else if (!Build.HARDWARE.isEmpty()) dev.put("soc", Build.HARDWARE);
        p.put("device", dev);
        p.put("cpu", cpu(arch, warnings));
        ActivityManager.MemoryInfo mi = memInfo(ctx);
        JSONObject mem = new JSONObject().put("totalMB", mi.totalMem >> 20).put("availableMB", mi.availMem >> 20);
        String meminfo = read("/proc/meminfo");
        mem.put("swapTotalMB", meminfoMB(meminfo, "SwapTotal")).put("swapFreeMB", meminfoMB(meminfo, "SwapFree"));
        p.put("memory", mem);
        StatFs fs = new StatFs(ctx.getFilesDir().getPath());
        p.put("storage", new JSONObject().put("dataDirFreeMB", fs.getAvailableBytes() >> 20).put("dataDirTotalMB", fs.getTotalBytes() >> 20));
        p.put("gpus", new JSONArray()).put("npus", new JSONArray());
        JSONObject comp = compute != null ? new JSONObject(compute.toString()) : new JSONObject();
        if (!comp.has("tflite")) BenchBackends.compute(comp, null);
        PackageManager pm = ctx.getPackageManager();
        boolean vk = pm.hasSystemFeature(PackageManager.FEATURE_VULKAN_HARDWARE_VERSION);
        JSONObject vulkan = new JSONObject().put("usable", vk).put("present", vk);
        if (vk) for (android.content.pm.FeatureInfo f : pm.getSystemAvailableFeatures())
            if (PackageManager.FEATURE_VULKAN_HARDWARE_VERSION.equals(f.name))
                vulkan.put("version", (f.version >> 22) + "." + ((f.version >> 12) & 0x3ff) + "." + (f.version & 0xfff)).put("via", "PackageManager");
        comp.put("vulkan", vulkan);
        boolean cl = new File("/vendor/lib64/libOpenCL.so").exists() || new File("/vendor/lib/libOpenCL.so").exists()
                || new File("/system/vendor/lib64/libOpenCL.so").exists();
        JSONObject ocl = new JSONObject().put("usable", false).put("present", cl);
        if (cl) ocl.put("notes", "vendor library present, not loaded by the node");
        comp.put("opencl", ocl);
        for (String k : new String[]{"cuda", "rocm", "openvino"}) comp.put(k, new JSONObject().put("usable", false).put("present", false));
        p.put("compute", comp);
        p.put("power", power(ctx));
        p.put("thermal", thermal());
        if (bench != null) p.put("bench", bench);
        if (warnings.length() > 0) p.put("warnings", warnings);
        return p;
    }

    private static JSONObject cpu(String arch, JSONArray warnings) throws JSONException {
        List<CpuInfo.Core> cores = CpuInfo.parse(read("/proc/cpuinfo"));
        int n = Runtime.getRuntime().availableProcessors();
        int min = 0, max = 0;
        for (CpuInfo.Core c : cores) {
            String base = "/sys/devices/system/cpu/cpu" + c.proc + "/cpufreq/";
            c.maxMHz = (int) (readLong(base + "cpuinfo_max_freq") / 1000);
            int mn = (int) (readLong(base + "cpuinfo_min_freq") / 1000);
            max = Math.max(max, c.maxMHz);
            if (mn > 0 && (min == 0 || mn < min)) min = mn;
        }
        JSONObject o = new JSONObject().put("arch", arch).put("cores", Math.max(n, cores.size())).put("threads", Math.max(n, cores.size()))
                .put("isa", new JSONArray(CpuInfo.isa(cores)));
        if (cores.isEmpty()) { warnings.put("cpu: /proc/cpuinfo not readable"); o.put("model", ""); return o; }
        CpuInfo.Core c0 = cores.get(0);
        String v = CpuInfo.vendor(c0.implementer);
        if (v != null) o.put("vendor", v);
        o.put("model", CpuInfo.name(c0.implementer, c0.part)).put("sockets", 1);
        if (min > 0) o.put("minMHz", min);
        if (max > 0) o.put("maxMHz", max);
        JSONArray cl = new JSONArray();
        for (CpuInfo.Cluster k : CpuInfo.clusters(cores)) {
            JSONObject j = new JSONObject().put("model", k.model).put("threads", k.threads);
            if (k.maxMHz > 0) j.put("maxMHz", k.maxMHz);
            cl.put(j);
        }
        if (cl.length() > 0) o.put("clusters", cl);
        String gov = read("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor").trim();
        if (!gov.isEmpty()) o.put("governor", gov);
        return o;
    }

    private static JSONObject power(Context ctx) throws JSONException {
        Intent b = ctx.registerReceiver(null, new IntentFilter(Intent.ACTION_BATTERY_CHANGED));
        JSONObject o = new JSONObject();
        if (b == null) return o.put("source", "unknown").put("batteryPresent", false);
        boolean present = b.getBooleanExtra(BatteryManager.EXTRA_PRESENT, false);
        int plugged = b.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0);
        o.put("source", plugged != 0 ? "ac" : present ? "battery" : "unknown").put("batteryPresent", present);
        int level = b.getIntExtra(BatteryManager.EXTRA_LEVEL, -1), scale = b.getIntExtra(BatteryManager.EXTRA_SCALE, -1);
        if (present && level >= 0 && scale > 0) o.put("batteryPercent", Math.round(level * 100f / scale));
        return o;
    }

    private static JSONObject thermal() throws JSONException {
        JSONObject o = new JSONObject();
        File[] zones = new File("/sys/class/thermal").listFiles((d, n) -> n.startsWith("thermal_zone"));
        if (zones == null) return o;
        JSONArray a = new JSONArray();
        double maxC = 0;
        for (File z : zones) {
            String type = read(new File(z, "type").getPath()).trim();
            long milli = readLong(new File(z, "temp").getPath());
            double c = Math.round(milli / 100.0) / 10.0;
            if (type.isEmpty() || c <= 0 || c > 150) continue;
            a.put(new JSONObject().put("type", type).put("tempC", c));
            maxC = Math.max(maxC, c);
            if (a.length() >= 16) break;
        }
        if (a.length() > 0) o.put("zones", a).put("maxTempC", maxC);
        return o;
    }

    /** The app build: version name + install/update time, so any update (even with the same name) re-runs the bench. */
    private static String build(Context ctx, String appVersion) {
        try { return appVersion + "@" + ctx.getPackageManager().getPackageInfo(ctx.getPackageName(), 0).lastUpdateTime; }
        catch (Exception e) { return appVersion; }
    }

    static String chassis(Context ctx) {
        UiModeManager ui = ctx.getSystemService(UiModeManager.class);
        if ((ui != null && ui.getCurrentModeType() == Configuration.UI_MODE_TYPE_TELEVISION)
                || ctx.getPackageManager().hasSystemFeature(PackageManager.FEATURE_LEANBACK)) return "tv";
        return ctx.getResources().getConfiguration().smallestScreenWidthDp >= 600 ? "tablet" : "phone";
    }

    private static boolean charging(Context ctx) {
        Intent b = ctx.registerReceiver(null, new IntentFilter(Intent.ACTION_BATTERY_CHANGED));
        return b != null && b.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0) != 0;
    }

    private static ActivityManager.MemoryInfo memInfo(Context ctx) {
        ActivityManager.MemoryInfo mi = new ActivityManager.MemoryInfo();
        ActivityManager am = ctx.getSystemService(ActivityManager.class);
        if (am != null) am.getMemoryInfo(mi);
        return mi;
    }

    /** {@code /proc/meminfo} field in MiB (0 when absent). */
    static long meminfoMB(String meminfo, String key) {
        for (String l : meminfo.split("\n")) {
            if (!l.startsWith(key + ":")) continue;
            String[] f = l.substring(key.length() + 1).trim().split("\\s+");
            try { return Long.parseLong(f[0]) >> 10; } catch (NumberFormatException e) { return 0; }
        }
        return 0;
    }

    /** The reference models copied from the APK's assets to {@code no_backup/refmodels} (files, so loaders can map them). */
    private static File extractModels(Context ctx) throws java.io.IOException {
        File dir = new File(ctx.getNoBackupFilesDir(), "refmodels");
        if (!dir.isDirectory() && !dir.mkdirs()) throw new java.io.IOException("cannot create the model directory");
        for (String n : new String[]{ProbeBench.REF_FILE, ProbeBench.FP32_FILE, ProbeBench.INT8_FILE}) {
            File f = new File(dir, n);
            try (InputStream in = ctx.getAssets().open("refmodels/" + n)) {
                if (f.length() == in.available() && in.available() > 0) continue;
                try (OutputStream out = new FileOutputStream(f)) {
                    byte[] buf = new byte[1 << 16];
                    for (int r; (r = in.read(buf)) > 0; ) out.write(buf, 0, r);
                }
            }
        }
        return dir;
    }

    private static JSONObject readCache(Context ctx) {
        try { return new JSONObject(new String(Files.readAllBytes(new File(ctx.getFilesDir(), CACHE).toPath()), StandardCharsets.UTF_8)); }
        catch (Throwable t) { return null; }
    }

    private static void writeCache(Context ctx, JSONObject o) throws java.io.IOException {
        File f = new File(ctx.getFilesDir(), CACHE), tmp = new File(ctx.getFilesDir(), CACHE + ".tmp");
        Files.write(tmp.toPath(), o.toString().getBytes(StandardCharsets.UTF_8));
        if (!tmp.renameTo(f)) throw new java.io.IOException("cannot write the probe cache");
    }

    private static String read(String path) {
        try { return new String(Files.readAllBytes(new File(path).toPath()), StandardCharsets.UTF_8); }
        catch (Throwable t) { return ""; }
    }

    private static long readLong(String path) {
        try { return Long.parseLong(read(path).trim()); } catch (NumberFormatException e) { return 0; }
    }
}
