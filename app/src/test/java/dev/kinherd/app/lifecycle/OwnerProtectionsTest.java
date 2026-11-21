// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.lifecycle;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.lifecycle.OwnerProtections.Decision;
import dev.kinherd.app.lifecycle.OwnerProtections.Rules;
import dev.kinherd.app.lifecycle.OwnerProtections.Sample;
import dev.kinherd.app.node.NodeProtocol;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import java.util.ArrayList;
import java.util.List;

/** The owner-protection rules (the Android counterpart of node-linux's guest policy). */
public class OwnerProtectionsTest {
    static final long NOW = 10_000_000L, MIN = 60_000L;
    final Rules phone = OwnerProtections.defaults(false, true), tv = OwnerProtections.defaults(true, false);

    /** A phone that is plugged in, screen off for an hour, cool, on Wi-Fi. */
    static Sample idle() { return new Sample(true, true, false, NOW - 60 * MIN, 0, false); }

    @Test public void defaultsPerDeviceType() {
        assertTrue(phone.requireCharging);
        assertTrue(phone.requireScreenOff);
        assertEquals(5, phone.idleMinutes);
        assertEquals(OwnerProtections.THERMAL_MODERATE, phone.pauseAtThermal);
        assertFalse(phone.allowMetered);
        assertFalse(tv.requireScreenOff);               // a TV serves while people watch
        assertEquals(OwnerProtections.THERMAL_SEVERE, tv.pauseAtThermal);
        assertEquals(tv, OwnerProtections.defaults(false, false)); // no battery: a TV-like box
    }

    @Test public void anIdleChargingPhoneServes() {
        Decision d = OwnerProtections.decide(phone, idle(), NOW);
        assertTrue(d.serving);
        assertEquals("serving", d.reason());
        assertEquals(0, d.resumeAtMs);
    }

    @Test public void onBatteryPauses() {
        Decision d = OwnerProtections.decide(phone, new Sample(true, false, false, NOW - 60 * MIN, 0, false), NOW);
        assertFalse(d.serving);
        assertEquals("on battery", d.reason());
        assertTrue(OwnerProtections.decide(phone.withCharging(false), new Sample(true, false, false, NOW - 60 * MIN, 0, false), NOW).serving);
    }

    @Test public void noBatteryCountsAsPlugged() {
        assertTrue(OwnerProtections.decide(tv, new Sample(false, false, true, 0, 0, false), NOW).serving);
    }

    @Test public void screenOnPausesAndTheIdleTimerResumes() {
        assertEquals("screen on", OwnerProtections.decide(phone, new Sample(true, true, true, 0, 0, false), NOW).reason());
        Sample justOff = new Sample(true, true, false, NOW - 2 * MIN, 0, false);
        Decision d = OwnerProtections.decide(phone, justOff, NOW);
        assertFalse(d.serving);
        assertEquals(NOW + 3 * MIN, d.resumeAtMs);
        assertTrue(OwnerProtections.decide(phone, justOff, NOW + 3 * MIN).serving);
        assertTrue(OwnerProtections.decide(phone.withIdleMinutes(0), justOff, NOW).serving);
        assertTrue(OwnerProtections.decide(phone.withScreenOff(false), new Sample(true, true, true, 0, 0, false), NOW).serving);
    }

    @Test public void heatPauses() {
        Sample warm = new Sample(true, true, false, NOW - 60 * MIN, OwnerProtections.THERMAL_MODERATE, false);
        Decision d = OwnerProtections.decide(phone, warm, NOW);
        assertFalse(d.serving);
        assertTrue(d.reason().contains("moderate"));
        assertTrue(OwnerProtections.decide(tv, warm, NOW).serving);   // the TV pauses only from "severe"
        assertTrue(OwnerProtections.decide(phone.withThermal(0), warm, NOW).serving);
        assertTrue(OwnerProtections.decide(phone, new Sample(true, true, false, NOW - 60 * MIN, -1, false), NOW).serving); // unknown
    }

    @Test public void meteredNetworkPauses() {
        Sample cell = new Sample(true, true, false, NOW - 60 * MIN, 0, true);
        assertEquals("on mobile or metered data", OwnerProtections.decide(phone, cell, NOW).reason());
        assertTrue(OwnerProtections.decide(phone.withMetered(true), cell, NOW).serving);
    }

    @Test public void severalReasonsHaveNoResumeTime() {
        Decision d = OwnerProtections.decide(phone, new Sample(true, false, false, NOW - MIN, 0, true), NOW);
        assertEquals(3, d.reasons.size());
        assertEquals(0, d.resumeAtMs);
    }

    @Test public void rulesRoundTripAndCycle() throws Exception {
        Rules r = phone.withIdleMinutes(15).withThermal(OwnerProtections.THERMAL_SEVERE).withMetered(true);
        assertEquals(r, Rules.fromJson(new JSONObject(r.json().toString()), tv));
        assertEquals(tv, Rules.fromJson(null, tv));
        assertEquals(phone.withIdleMinutes(3).idleMinutes, 3);
        assertEquals(10, phone.nextIdle().idleMinutes);
        assertEquals(0, phone.withIdleMinutes(60).nextIdle().idleMinutes);
        assertEquals(0, phone.withThermal(OwnerProtections.THERMAL_SEVERE).nextThermal().pauseAtThermal);
        assertEquals(1, phone.withThermal(0).nextThermal().pauseAtThermal);
        assertEquals(0, new Rules(true, true, -5, -1, false).idleMinutes);
    }

    @Test public void protocolJson() throws Exception {
        JSONObject o = OwnerProtections.protocolJson(phone, OwnerProtections.decide(phone, new Sample(true, false, false, 0, 0, false), NOW));
        assertTrue(o.getBoolean("requireCharging"));
        assertTrue(o.getBoolean("requireIdle"));
        assertTrue(o.getBoolean("screenOff"));
        assertEquals(5, o.getInt("idleMinutes"));
        assertEquals("moderate", o.getString("maxThermal"));
        assertFalse(o.getBoolean("allowMetered"));
        assertFalse(o.getBoolean("serving"));
        assertEquals("on battery", o.getString("reason"));
        JSONObject t = OwnerProtections.protocolJson(tv, OwnerProtections.decide(tv, new Sample(false, false, true, 0, 0, false), NOW));
        assertTrue(t.getBoolean("serving"));
        assertFalse(t.has("reason"));
        assertEquals(0, t.getInt("idleMinutes"));
        // hello and heartbeat carry it; without it nothing changes (older hubs ignore the field)
        JSONObject h = new JSONObject(NodeProtocol.hello("n", "0.2", new JSONArray(), new JSONObject(), null, null, o));
        assertEquals("on battery", h.getJSONObject("protections").getString("reason"));
        assertFalse(new JSONObject(NodeProtocol.hello("n", "0.2", new JSONArray(), new JSONObject(), null, null)).has("protections"));
        assertTrue(new JSONObject(NodeProtocol.heartbeat(new JSONArray(), 0, null, t)).getJSONObject("protections").getBoolean("serving"));
    }

    @Test public void gateStartsPausedAndReportsChanges() throws Exception {
        ProtectionGate g = new ProtectionGate(phone);
        List<Boolean> seen = new ArrayList<>();
        g.setListener(x -> seen.add(x.serving()));
        assertFalse(g.serving());                       // nothing served before the first check
        assertEquals("checking the device", g.decision().reason());
        assertTrue(g.update(idle(), NOW));
        assertFalse(g.update(idle(), NOW));             // same decision: no event
        assertTrue(g.update(new Sample(true, false, false, NOW - 60 * MIN, 0, false), NOW)); // unplugged
        assertFalse(g.serving());
        g.setRules(phone.withCharging(false), NOW);     // the owner allows battery: serves again at once
        assertTrue(g.serving());
        g.setRules(phone.withCharging(false).withMetered(true), NOW); // same decision, new rules: still reported
        assertEquals(List.of(true, false, true, true), seen);
        assertTrue(g.json().getBoolean("allowMetered"));
    }

    @Test public void backgroundWorkWaitsForTheFirstDecision() throws Exception {
        ProtectionGate g = new ProtectionGate(OwnerProtections.defaults(false, true));
        assertEquals("checking the device", g.backgroundWorkBlocked(10)); // no sample yet: still checking
        Thread t = new Thread(() -> { try { Thread.sleep(50); } catch (InterruptedException ignored) {} g.update(idle(), NOW); });
        t.start();
        assertEquals(null, g.backgroundWorkBlocked(5_000)); // the first sample says serving
        t.join();
        ProtectionGate tv = new ProtectionGate(OwnerProtections.defaults(false, true));
        tv.update(new Sample(true, false, true, 0, 0, false), NOW); // on battery, screen on
        assertTrue(tv.backgroundWorkBlocked(10) != null);
    }
}
