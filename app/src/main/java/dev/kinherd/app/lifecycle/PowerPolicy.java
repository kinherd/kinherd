// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.lifecycle;

/**
 * When to hold the partial wake lock: always with {@code keepAwake}, otherwise only on external power. A device that
 * reports no battery (TVs, set-top boxes, a missing ACTION_BATTERY_CHANGED) counts as mains-powered.
 */
public final class PowerPolicy {
    private PowerPolicy() {}

    /**
     * @param batteryReported whether the system reported battery state at all
     * @param batteryPresent  BatteryManager.EXTRA_PRESENT
     * @param plugged         BatteryManager.EXTRA_PLUGGED (0 = on battery; AC/USB/wireless/dock otherwise)
     */
    public static boolean holdWakeLock(boolean keepAwake, boolean batteryReported, boolean batteryPresent, int plugged) {
        if (keepAwake) return true;
        if (!batteryReported || !batteryPresent) return true;
        return plugged != 0;
    }
}
