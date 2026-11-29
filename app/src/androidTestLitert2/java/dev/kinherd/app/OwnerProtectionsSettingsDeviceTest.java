// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

import android.content.Context;
import android.view.View;
import android.view.ViewGroup;
import android.widget.TextView;

import androidx.test.core.app.ActivityScenario;
import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;

import dev.kinherd.app.lifecycle.OwnerProtections;
import dev.kinherd.app.ui.GatewayInput;
import dev.kinherd.app.ui.GatewayMonitor;

import org.junit.Test;
import org.junit.runner.RunWith;

import java.util.concurrent.atomic.AtomicReference;

/**
 * A hub-linked phone's Settings show the owner protections, and the owner can switch "Only while the screen is off"
 * off (a phone that stays on its charger as a server): the saved rule changes.
 */
@RunWith(AndroidJUnit4.class)
public class OwnerProtectionsSettingsDeviceTest {
    static GatewayInput linked() {
        GatewayInput in = new GatewayInput();
        in.configured = true;
        in.servingEnabled = in.serviceRunning = in.coreRunning = true;
        in.name = "pixel-7-pro";
        GatewayInput.Link l = new GatewayInput.Link();
        l.url = "wss://hub.example.com/v1/nodes/connect";
        l.hubName = "cell";
        l.nodeName = "pixel-7-pro";
        l.state = "CONNECTED";
        in.link = l;
        in.protections = new GatewayInput.Protections();
        in.protections.requireCharging = true;
        in.protections.requireScreenOff = true;
        in.protections.idleMinutes = 5;
        in.protections.pauseAtThermal = "moderate";
        in.protections.hasBattery = true;
        in.protections.serving = false;
        in.protections.reasons.add("screen on");
        return in;
    }

    static View find(View v, String text) {
        if (v instanceof TextView && text.contentEquals(((TextView) v).getText()) && v.isShown()) return v;
        if (v instanceof ViewGroup) for (int i = 0; i < ((ViewGroup) v).getChildCount(); i++) {
            View f = find(((ViewGroup) v).getChildAt(i), text);
            if (f != null) return f;
        }
        return null;
    }

    static void texts(View v, StringBuilder out) {
        if (v instanceof TextView && v.isShown()) out.append('[').append(((TextView) v).getText()).append("] ");
        if (v instanceof ViewGroup) for (int i = 0; i < ((ViewGroup) v).getChildCount(); i++) texts(((ViewGroup) v).getChildAt(i), out);
    }

    static View clickableAncestor(View v) {
        for (View p = v; p != null; p = p.getParent() instanceof View ? (View) p.getParent() : null) if (p.isClickable()) return p;
        return null;
    }

    @Test public void theScreenOffRuleIsReachableAndCanBeTurnedOff() throws Exception {
        Context c = InstrumentationRegistry.getInstrumentation().getTargetContext();
        OwnerProtections.Rules before = ProtectionMonitor.rules(c);
        ProtectionMonitor.save(c, before.withScreenOff(true));
        try (ActivityScenario<MainActivity> sc = ActivityScenario.launch(MainActivity.class)) {
            GatewayInput in = linked();
            sc.onActivity(a -> GatewayMonitor.get().install(() -> in)); // fake facts, as the debug preview does
            AtomicReference<View> home = new AtomicReference<>();
            for (int i = 0; i < 50 && home.get() == null; i++) { // the linked state's root screen (Home) first
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
                sc.onActivity(a -> home.set(find(a.getWindow().getDecorView(), "Paused by your protections")));
                if (home.get() == null) Thread.sleep(100);
            }
            assertNotNull("the Home screen of a linked, paused phone", home.get());
            sc.onActivity(a -> a.openSettings());
            AtomicReference<View> header = new AtomicReference<>(), screenOff = new AtomicReference<>();
            for (int i = 0; i < 50 && screenOff.get() == null; i++) { // the monitor's first tick renders the card
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
                sc.onActivity(a -> {
                    View root = a.getWindow().getDecorView();
                    header.set(find(root, "Owner protections"));
                    screenOff.set(find(root, "Only while the screen is off"));
                });
                if (screenOff.get() == null) Thread.sleep(100);
            }
            assertNotNull("the Owner protections section is shown", header.get());
            StringBuilder seen = new StringBuilder();
            sc.onActivity(a -> texts(a.getWindow().getDecorView(), seen));
            assertNotNull("the screen-off switch is shown; on screen: " + seen, screenOff.get());
            View row = clickableAncestor(screenOff.get());
            assertNotNull("the screen-off row can be tapped", row);
            assertTrue(ProtectionMonitor.rules(c).requireScreenOff);
            sc.onActivity(a -> row.performClick());
            boolean off = false;
            for (int i = 0; i < 50 && !off; i++) { off = !ProtectionMonitor.rules(c).requireScreenOff; if (!off) Thread.sleep(100); }
            assertTrue("tapping it turned the rule off", off);
            assertFalse(ProtectionMonitor.rules(c).requireScreenOff);
        } finally {
            ProtectionMonitor.save(c, before); // leave the device as it was
        }
    }
}
