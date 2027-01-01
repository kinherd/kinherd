// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotEquals;

import dev.kinherd.app.lifecycle.OwnerProtections;

import org.junit.Test;

/**
 * The home banner tells the truth about serving (A3-05), and a failed recipe says why in plain words (A3-02);
 * pairing problems keep the device limit and example addresses apart from a denial (A3-06, A3-07).
 */
public class PausedBannerTest {
    static GatewayInput connected(boolean serving) {
        GatewayInput in = new GatewayInput();
        in.configured = true; in.servingEnabled = true; in.serviceRunning = true; in.coreRunning = true;
        in.link = new GatewayInput.Link();
        in.link.state = "CONNECTED"; in.link.hubName = "home-hub"; in.link.url = "wss://hub.example.com/v1/nodes/connect";
        in.protections = new GatewayInput.Protections();
        in.protections.serving = serving;
        if (!serving) {
            in.protections.reasons.add("screen on");
            in.protections.codes.add(OwnerProtections.Reason.SCREEN_ON);
            in.protections.reasons.add("on battery");
            in.protections.codes.add(OwnerProtections.Reason.ON_BATTERY);
        }
        return in;
    }

    @Test public void pausedByProtectionsIsNeverServing() {
        UiState s = GatewayPresenter.present(connected(false), PairingProgress.IDLE);
        assertEquals(UiState.Banner.PROTECTED, s.banner);
        assertEquals(UiState.Tone.WARN, s.tone);
        assertEquals(OwnerProtections.Reason.SCREEN_ON, s.protections.codes.get(0)); // the title names the first reason
        assertEquals(2, s.protections.codes.size());
        UiState on = GatewayPresenter.present(connected(true), PairingProgress.IDLE);
        assertEquals(UiState.Banner.SERVING, on.banner);
        assertEquals(UiState.Tone.GOOD, on.tone);
        assertNotEquals(s.digest, on.digest);
    }

    @Test public void otherStatesWinOverTheProtections() {
        GatewayInput pending = connected(false);
        pending.link.pending = true;
        assertEquals(UiState.Banner.PENDING, GatewayPresenter.banner(pending));
        GatewayInput off = connected(false);
        off.servingEnabled = false; off.serviceRunning = false;
        assertEquals(UiState.Banner.PAUSED, GatewayPresenter.banner(off)); // paused by the owner's own switch
        GatewayInput none = connected(true);
        none.protections = null; // an older core without protections
        assertEquals(UiState.Banner.SERVING, GatewayPresenter.banner(none));
    }

    /** The detail counts down each second; a screen reader gets the reason instead. */
    @Test public void theReconnectSecondsAreNotReadOut() {
        for (String detail : new String[]{"The hub is offline. Next try in 12 s.", "The hub is offline. Next try in 11 s."})
            assertEquals("Reconnecting. The hub is offline.",
                    Texts.bannerDescription(UiState.Banner.RECONNECTING, "Reconnecting", detail, "The hub is offline."));
        assertEquals("Serving. For home-hub.", Texts.bannerDescription(UiState.Banner.SERVING, "Serving", "For home-hub.", ""));
        assertEquals("Local. ", Texts.bannerDescription(UiState.Banner.LOCAL_ONLY, "Local", null, ""));
    }

    @Test public void reasonCodesFollowTheDecision() {
        OwnerProtections.Rules phone = OwnerProtections.defaults(false, true);
        OwnerProtections.Decision d = OwnerProtections.decide(phone, new OwnerProtections.Sample(true, false, true, 0, 0, true), 10_000);
        assertEquals(java.util.List.of(OwnerProtections.Reason.ON_BATTERY, OwnerProtections.Reason.METERED, OwnerProtections.Reason.SCREEN_ON), d.codes);
        assertEquals(d.reasons.size(), d.codes.size());
        d = OwnerProtections.decide(phone, new OwnerProtections.Sample(true, true, false, 0, 0, false), 60_000);
        assertEquals(java.util.List.of(OwnerProtections.Reason.SCREEN_RECENTLY_OFF), d.codes);
        d = OwnerProtections.decide(phone, new OwnerProtections.Sample(true, true, false, 0, OwnerProtections.THERMAL_SEVERE, false), 3_600_000);
        assertEquals(java.util.List.of(OwnerProtections.Reason.WARM), d.codes);
        assertEquals(java.util.List.of(OwnerProtections.Reason.STARTING), OwnerProtections.Decision.STARTING.codes);
        assertEquals(java.util.List.of(), OwnerProtections.decide(phone, new OwnerProtections.Sample(true, true, false, 0, 0, false), 3_600_000).codes);
    }

    static GatewayInput.RecipeIn failed(String notes) {
        GatewayInput.RecipeIn r = new GatewayInput.RecipeIn();
        r.id = "tv"; r.title = "TV"; r.version = 2; r.outcome = "failed"; r.outcomeVersion = 2; r.outcomeNotes = notes;
        return r;
    }

    @Test public void recipeFailuresInPlainWords() {
        assertEquals(UiState.RecipeProblem.UNTRUSTED_KEY, GatewayPresenter.recipe(failed(
                "signature: signed by untrusted key 9f0a19140a5e6b4f (no trustedPublishers configured)")).problem);
        assertEquals(UiState.RecipeProblem.NOT_READY, GatewayPresenter.recipe(failed("node not ready")).problem);
        assertEquals(UiState.RecipeProblem.DOWNLOAD, GatewayPresenter.recipe(failed("package effnet v1: HTTP 500")).problem);
        assertEquals(UiState.RecipeProblem.OTHER, GatewayPresenter.recipe(failed("")).problem); // never a bare "Failed"
        assertEquals(UiState.RecipeProblem.OTHER, GatewayPresenter.recipe(failed("expectation not met: p50InvokeMs 55")).problem);
        GatewayInput.RecipeIn ok = failed("installed");
        ok.outcome = "applied";
        assertEquals(UiState.RecipeProblem.NONE, GatewayPresenter.recipe(ok).problem);
        // the raw notes stay available as details
        assertEquals("node not ready", GatewayPresenter.recipe(failed("node not ready")).detail);
    }

    @Test public void pairingProblemsForLimitsAndExamples() {
        assertEquals(Problems.Pairing.DEVICE_LIMIT, Problems.pairing("Pairing failed: device_limit: this account has reached its device limit"));
        assertEquals(Problems.Pairing.DEVICE_LIMIT, Problems.pairing("Pairing failed: denied: this account has reached its device limit; remove a device first"));
        assertEquals(Problems.Pairing.DENIED, Problems.pairing("Pairing failed: this device was denied on the hub"));
        assertEquals(Problems.Pairing.EXAMPLE_HUB, Problems.pairing("hub: hub.example.com is an example address, not a hub"));
        assertEquals(Problems.Pairing.INVALID_HUB, Problems.pairing("hub: enter the hub's address (an https URL)"));
    }
}
