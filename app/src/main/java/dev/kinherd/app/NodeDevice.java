// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.app.ActivityManager;
import android.content.Context;
import android.os.Build;

import dev.kinherd.app.runtime.LiteRtRunnerFactory;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

/**
 * The {@code "device"} object of the node's hello: manufacturer and model from {@link Build}, the SoC
 * ({@code Build.SOC_MODEL} on API 31+, else {@code ro.board.platform}, else {@code Build.HARDWARE}), total RAM from
 * {@link ActivityManager.MemoryInfo}, the accelerators of this build flavor's runtime, and for recipe matching the
 * supported ABIs ({@code abi}, a list, preferred first), {@code osVersion} and {@code sdkInt}. Also sent when pairing.
 */
final class NodeDevice {
    private NodeDevice() {}

    static JSONObject json(Context ctx) {
        try {
            ActivityManager.MemoryInfo mi = new ActivityManager.MemoryInfo();
            ActivityManager am = ctx.getSystemService(ActivityManager.class);
            if (am != null) am.getMemoryInfo(mi);
            return new JSONObject().put("manufacturer", Build.MANUFACTURER).put("model", Build.MODEL).put("soc", soc())
                    .put("os", "Android " + Build.VERSION.RELEASE + " (API " + Build.VERSION.SDK_INT + ")")
                    .put("ramMB", mi.totalMem / (1024 * 1024)).put("accelerators", new JSONArray(LiteRtRunnerFactory.accelerators()))
                    .put("abi", new JSONArray(java.util.Arrays.asList(Build.SUPPORTED_ABIS))) // preferred first; recipes match any
                    .put("osVersion", Build.VERSION.RELEASE).put("sdkInt", Build.VERSION.SDK_INT)
                    .put("cpus", Runtime.getRuntime().availableProcessors());
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }

    private static String soc() {
        if (Build.VERSION.SDK_INT >= 31 && !Build.SOC_MODEL.isEmpty() && !Build.UNKNOWN.equals(Build.SOC_MODEL))
            return Build.SOC_MANUFACTURER.isEmpty() || Build.UNKNOWN.equals(Build.SOC_MANUFACTURER) ? Build.SOC_MODEL
                    : Build.SOC_MANUFACTURER + " " + Build.SOC_MODEL;
        try {
            Object v = Class.forName("android.os.SystemProperties").getMethod("get", String.class).invoke(null, "ro.board.platform");
            if (v instanceof String && !((String) v).isEmpty()) return (String) v;
        } catch (Throwable ignored) {}
        return Build.HARDWARE;
    }
}
