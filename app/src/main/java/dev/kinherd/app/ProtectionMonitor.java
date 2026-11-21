// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.app.UiModeManager;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.IntentFilter;
import android.content.SharedPreferences;
import android.content.res.Configuration;
import android.net.ConnectivityManager;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.os.BatteryManager;
import android.os.PowerManager;

import dev.kinherd.app.lifecycle.OwnerProtections;
import dev.kinherd.app.lifecycle.ProtectionGate;

import org.json.JSONObject;

import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;

/**
 * Feeds {@link ProtectionGate#NODE} with the device's state (docs/NODE_PROTOCOL.md "Owner protections"): battery /
 * plugged (ACTION_BATTERY_CHANGED), screen on / off (ACTION_SCREEN_ON/OFF, PowerManager.isInteractive), thermal
 * status (PowerManager thermal listener) and whether the default network is metered. Re-evaluates on every event and
 * every {@value #TICK_S} s (the idle timer). Rules come from {@link #rules} (the owner's settings, else the defaults
 * for this device type). Started and stopped by {@link GatewayService}.
 */
final class ProtectionMonitor {
    static final long TICK_S = 15;
    private static final String FILE = "protections", RULES = "rules";

    private final Context app;
    private final ProtectionGate gate;
    private final ScheduledExecutorService tick = Executors.newSingleThreadScheduledExecutor(r -> {
        Thread t = new Thread(r, "protections"); t.setDaemon(true); return t; });
    private final PowerManager pm;
    private final ConnectivityManager cm;
    private final PowerManager.OnThermalStatusChangedListener thermal = s -> evaluate();
    private volatile boolean screenOn, metered, plugged, hasBattery;
    private volatile int thermalStatus = -1;
    /** Wall-clock time the screen went off (or when monitoring began, if it was already off). */
    private volatile long screenOffSince;
    private ConnectivityManager.NetworkCallback net;

    private final BroadcastReceiver receiver = new BroadcastReceiver() {
        @Override public void onReceive(Context c, Intent i) {
            String a = i.getAction();
            if (Intent.ACTION_SCREEN_OFF.equals(a)) { screenOn = false; screenOffSince = System.currentTimeMillis(); }
            else if (Intent.ACTION_SCREEN_ON.equals(a)) screenOn = true;
            else if (Intent.ACTION_BATTERY_CHANGED.equals(a)) battery(i);
            evaluate();
        }
    };

    ProtectionMonitor(Context ctx, ProtectionGate gate) {
        app = ctx.getApplicationContext();
        this.gate = gate;
        pm = app.getSystemService(PowerManager.class);
        cm = app.getSystemService(ConnectivityManager.class);
    }

    void start() {
        gate.setRules(rules(app), System.currentTimeMillis());
        screenOn = pm == null || pm.isInteractive();
        screenOffSince = System.currentTimeMillis();
        IntentFilter f = new IntentFilter(Intent.ACTION_SCREEN_ON);
        f.addAction(Intent.ACTION_SCREEN_OFF);
        f.addAction(Intent.ACTION_BATTERY_CHANGED); // sticky: the current state arrives at once
        Intent b = app.registerReceiver(receiver, f);
        if (b != null) battery(b); else hasBattery = false;
        if (pm != null) {
            thermalStatus = pm.getCurrentThermalStatus();
            pm.addThermalStatusListener(tick, thermal);
        }
        if (cm != null) {
            net = new ConnectivityManager.NetworkCallback() {
                @Override public void onCapabilitiesChanged(Network n, NetworkCapabilities nc) {
                    metered = !nc.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED)
                            && !nc.hasCapability(NetworkCapabilities.NET_CAPABILITY_TEMPORARILY_NOT_METERED);
                    evaluate();
                }
                @Override public void onLost(Network n) { metered = false; evaluate(); }
            };
            cm.registerDefaultNetworkCallback(net);
        }
        evaluate();
        tick.scheduleWithFixedDelay(this::evaluate, TICK_S, TICK_S, TimeUnit.SECONDS);
    }

    void stop() {
        tick.shutdownNow();
        try { app.unregisterReceiver(receiver); } catch (RuntimeException ignored) {}
        if (pm != null) try { pm.removeThermalStatusListener(thermal); } catch (RuntimeException ignored) {}
        if (cm != null && net != null) try { cm.unregisterNetworkCallback(net); } catch (RuntimeException ignored) {}
    }

    private void battery(Intent b) {
        hasBattery = b.getBooleanExtra(BatteryManager.EXTRA_PRESENT, false);
        plugged = b.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0) != 0;
    }

    private void evaluate() {
        if (pm != null && pm.isInteractive() != screenOn) { // a missed broadcast (e.g. while the receiver was being registered)
            screenOn = pm.isInteractive();
            if (!screenOn) screenOffSince = System.currentTimeMillis();
        }
        if (pm != null) thermalStatus = pm.getCurrentThermalStatus();
        gate.update(new OwnerProtections.Sample(hasBattery, plugged, screenOn, screenOffSince, thermalStatus, metered), System.currentTimeMillis());
    }

    // ---- the owner's rules ----

    static boolean television(Context c) {
        UiModeManager um = c.getSystemService(UiModeManager.class);
        return um != null && um.getCurrentModeType() == Configuration.UI_MODE_TYPE_TELEVISION;
    }

    static boolean hasBattery(Context c) {
        Intent b = c.registerReceiver(null, new IntentFilter(Intent.ACTION_BATTERY_CHANGED));
        return b != null && b.getBooleanExtra(BatteryManager.EXTRA_PRESENT, false);
    }

    static OwnerProtections.Rules defaults(Context c) { return OwnerProtections.defaults(television(c), hasBattery(c)); }

    /** The saved rules, else the defaults for this device. */
    static OwnerProtections.Rules rules(Context c) {
        OwnerProtections.Rules def = defaults(c);
        String s = prefs(c).getString(RULES, null);
        if (s == null) return def;
        try { return OwnerProtections.Rules.fromJson(new JSONObject(s), def); } catch (Exception e) { return def; }
    }

    /** Saves the owner's rules and applies them at once (the gate's listener tells the hub). */
    static void save(Context c, OwnerProtections.Rules r) {
        prefs(c).edit().putString(RULES, r.json().toString()).apply();
        ProtectionGate.NODE.setRules(r, System.currentTimeMillis());
    }

    private static SharedPreferences prefs(Context c) { return c.getApplicationContext().getSharedPreferences(FILE, Context.MODE_PRIVATE); }

}
