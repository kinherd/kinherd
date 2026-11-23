// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.lifecycle;

import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;

/**
 * Owner protections: when a node serves at all, so that lending the device to the hub (and, later, the market) never
 * costs its owner battery, responsiveness, heat or mobile data. The Android counterpart of node-linux's guest policy
 * ({@code requireAC}, {@code requireIdle}/{@code idleMinutes}, {@code maxTempC}). While the rules are not met the node
 * stays connected and keeps reporting its models, marked {@code "serving": false} in its protections (so the hub
 * lists them but routes elsewhere), and refuses jobs, like a paused Linux
 * node. Pure Java: the Android side only feeds {@link Sample}s ({@code ProtectionMonitor}).
 */
public final class OwnerProtections {
    private OwnerProtections() {}

    /** PowerManager.THERMAL_STATUS_* names, index = status (0 none … 6 shutdown). */
    public static final String[] THERMAL = {"none", "light", "moderate", "severe", "critical", "emergency", "shutdown"};
    /** PowerManager.THERMAL_STATUS_MODERATE / _SEVERE. */
    public static final int THERMAL_MODERATE = 2, THERMAL_SEVERE = 3;
    /** Idle-minute choices offered in settings. */
    public static final int[] IDLE_CHOICES = {0, 1, 5, 10, 15, 30, 60};

    /** The owner's rules (settings; defaults per device type). */
    public static final class Rules {
        /** Serve only on external power (a device without a battery always counts as plugged in). */
        public final boolean requireCharging;
        /** Serve only while the screen is off (the owner is not using the device)… */
        public final boolean requireScreenOff;
        /** … and has been off for this long (0 = at once). */
        public final int idleMinutes;
        /** Pause at this thermal status or worse (THERMAL index; 0 = never). */
        public final int pauseAtThermal;
        /** Also serve while the default network is metered (mobile data, a metered hotspot). */
        public final boolean allowMetered;

        public Rules(boolean requireCharging, boolean requireScreenOff, int idleMinutes, int pauseAtThermal, boolean allowMetered) {
            this.requireCharging = requireCharging; this.requireScreenOff = requireScreenOff;
            this.idleMinutes = Math.max(0, Math.min(24 * 60, idleMinutes));
            this.pauseAtThermal = pauseAtThermal <= 0 ? 0 : Math.min(THERMAL.length - 1, pauseAtThermal);
            this.allowMetered = allowMetered;
        }

        public Rules withCharging(boolean v) { return new Rules(v, requireScreenOff, idleMinutes, pauseAtThermal, allowMetered); }
        public Rules withScreenOff(boolean v) { return new Rules(requireCharging, v, idleMinutes, pauseAtThermal, allowMetered); }
        public Rules withIdleMinutes(int v) { return new Rules(requireCharging, requireScreenOff, v, pauseAtThermal, allowMetered); }
        public Rules withThermal(int v) { return new Rules(requireCharging, requireScreenOff, idleMinutes, v, allowMetered); }
        public Rules withMetered(boolean v) { return new Rules(requireCharging, requireScreenOff, idleMinutes, pauseAtThermal, v); }

        /** The next idle-minute choice after the current one (settings cycles through {@link #IDLE_CHOICES}). */
        public Rules nextIdle() {
            for (int c : IDLE_CHOICES) if (c > idleMinutes) return withIdleMinutes(c);
            return withIdleMinutes(IDLE_CHOICES[0]);
        }

        /** Off → light → moderate → severe → off. */
        public Rules nextThermal() { return withThermal(pauseAtThermal >= THERMAL_SEVERE ? 0 : pauseAtThermal + 1); }

        /** For the preferences file. */
        public JSONObject json() {
            try {
                return new JSONObject().put("requireCharging", requireCharging).put("requireScreenOff", requireScreenOff)
                        .put("idleMinutes", idleMinutes).put("pauseAtThermal", pauseAtThermal).put("allowMetered", allowMetered);
            } catch (JSONException e) { throw new IllegalStateException(e); }
        }

        /** Rules saved with {@link #json}; missing fields take {@code def}'s value. */
        public static Rules fromJson(JSONObject o, Rules def) {
            if (o == null) return def;
            return new Rules(o.optBoolean("requireCharging", def.requireCharging), o.optBoolean("requireScreenOff", def.requireScreenOff),
                    o.optInt("idleMinutes", def.idleMinutes), o.optInt("pauseAtThermal", def.pauseAtThermal), o.optBoolean("allowMetered", def.allowMetered));
        }

        @Override public boolean equals(Object x) {
            if (!(x instanceof Rules)) return false;
            Rules r = (Rules) x;
            return r.requireCharging == requireCharging && r.requireScreenOff == requireScreenOff && r.idleMinutes == idleMinutes
                    && r.pauseAtThermal == pauseAtThermal && r.allowMetered == allowMetered;
        }

        @Override public int hashCode() { return json().toString().hashCode(); }
    }

    /**
     * Defaults per device type. A TV (or anything without a battery) is always plugged in and its screen is on while
     * people watch, which is when it is meant to serve: only heat and metered data pause it. A phone or tablet serves
     * only while charging with the screen off for 5 minutes, and pauses from "moderate" heat on.
     */
    public static Rules defaults(boolean television, boolean hasBattery) {
        if (television || !hasBattery) return new Rules(true, false, 0, THERMAL_SEVERE, false);
        return new Rules(true, true, 5, THERMAL_MODERATE, false);
    }

    /** One observation of the device. */
    public static final class Sample {
        /** Whether the device has a battery at all (TVs: no; counts as always plugged). */
        public final boolean hasBattery;
        /** On external power (AC, USB, wireless, dock). */
        public final boolean plugged;
        /** Screen on / device interactive (PowerManager.isInteractive). */
        public final boolean screenOn;
        /** When the screen last went off (or when observation started, if it was already off); ignored while on. */
        public final long screenOffSinceMs;
        /** PowerManager thermal status, -1 = unknown. */
        public final int thermal;
        /** The default network is metered (mobile data, metered Wi-Fi); false when unknown or none. */
        public final boolean metered;

        public Sample(boolean hasBattery, boolean plugged, boolean screenOn, long screenOffSinceMs, int thermal, boolean metered) {
            this.hasBattery = hasBattery; this.plugged = plugged; this.screenOn = screenOn; this.screenOffSinceMs = screenOffSinceMs;
            this.thermal = thermal; this.metered = metered;
        }
    }

    /** Why a node is paused, as codes the UI turns into translated text (the English {@link Decision#reasons} go to the hub). */
    public enum Reason { STARTING, ON_BATTERY, WARM, METERED, SCREEN_ON, SCREEN_RECENTLY_OFF }

    /** The result: serve or pause, and why. */
    public static final class Decision {
        public final boolean serving;
        /** Human reasons for a pause, empty while serving. */
        public final List<String> reasons;
        /** The same reasons as codes, in the same order. */
        public final List<Reason> codes;
        /** Earliest time serving resumes if nothing else changes (the idle timer), 0 = not predictable / serving. */
        public final long resumeAtMs;

        Decision(boolean serving, List<String> reasons, List<Reason> codes, long resumeAtMs) {
            this.serving = serving; this.reasons = Collections.unmodifiableList(reasons); this.codes = Collections.unmodifiableList(codes);
            this.resumeAtMs = resumeAtMs;
        }

        /** Before the first sample: paused, so nothing is served before the rules were checked. */
        public static final Decision STARTING = new Decision(false, Collections.singletonList("checking the device"),
                Collections.singletonList(Reason.STARTING), 0);

        public String reason() { return serving ? "serving" : String.join("; ", reasons); }

        @Override public boolean equals(Object x) {
            return x instanceof Decision && ((Decision) x).serving == serving && ((Decision) x).reasons.equals(reasons)
                    && ((Decision) x).resumeAtMs == resumeAtMs;
        }

        @Override public int hashCode() { return reasons.hashCode() * 31 + (serving ? 1 : 0); }
    }

    /** Applies {@code r} to {@code s} at {@code nowMs}. */
    public static Decision decide(Rules r, Sample s, long nowMs) {
        List<String> why = new ArrayList<>();
        List<Reason> codes = new ArrayList<>();
        long resume = 0;
        if (r.requireCharging && s.hasBattery && !s.plugged) { why.add("on battery"); codes.add(Reason.ON_BATTERY); }
        if (r.pauseAtThermal > 0 && s.thermal >= r.pauseAtThermal) {
            why.add("device is warm (thermal status " + THERMAL[Math.min(s.thermal, THERMAL.length - 1)] + ")");
            codes.add(Reason.WARM);
        }
        if (!r.allowMetered && s.metered) { why.add("on mobile or metered data"); codes.add(Reason.METERED); }
        if (r.requireScreenOff) {
            if (s.screenOn) { why.add("screen on"); codes.add(Reason.SCREEN_ON); }
            else {
                long need = r.idleMinutes * 60_000L, at = s.screenOffSinceMs + need;
                if (nowMs < at) {
                    why.add("screen off for less than " + r.idleMinutes + " min");
                    codes.add(Reason.SCREEN_RECENTLY_OFF);
                    resume = at;
                }
            }
        }
        boolean serving = why.isEmpty();
        // only the idle timer is predictable; with any other reason there is no resume time
        if (!serving && (why.size() > 1 || resume == 0)) resume = 0;
        return new Decision(serving, why, codes, serving ? 0 : resume);
    }

    /**
     * The {@code "protections"} object for hello and heartbeat (docs/NODE_PROTOCOL.md): the rules this node enforces
     * and whether it serves now.
     */
    public static JSONObject protocolJson(Rules r, Decision d) {
        try {
            JSONObject o = new JSONObject().put("requireCharging", r.requireCharging).put("requireIdle", r.requireScreenOff)
                    .put("idleMinutes", r.requireScreenOff ? r.idleMinutes : 0).put("screenOff", r.requireScreenOff)
                    .put("allowMetered", r.allowMetered).put("serving", d.serving);
            if (r.pauseAtThermal > 0) o.put("maxThermal", THERMAL[r.pauseAtThermal]);
            if (!d.serving) o.put("reason", d.reason());
            return o;
        } catch (JSONException e) { throw new IllegalStateException(e); }
    }
}
