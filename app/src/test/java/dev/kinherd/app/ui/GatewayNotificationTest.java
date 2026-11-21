// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

import org.junit.Test;

public class GatewayNotificationTest {
    private static GatewayInput serving() {
        GatewayInput in = new GatewayInput();
        in.configured = true; in.servingEnabled = true; in.serviceRunning = true; in.coreRunning = true;
        in.link = new GatewayInput.Link();
        in.link.state = "CONNECTED"; in.link.hubName = "home-hub"; in.link.url = "wss://ai.example.com/v1/nodes/connect"; in.link.served = 1284;
        in.directConfigured = true;
        in.direct = new GatewayInput.Direct();
        in.direct.serving = true; in.direct.served = 14; in.direct.servedOk = 12;
        GatewayInput.Model m = new GatewayInput.Model();
        m.id = "clip"; m.name = "CLIP"; m.state = "loaded";
        in.models.add(m);
        return in;
    }

    @Test public void startingBeforeAnyState() {
        GatewayNotification.Content c = GatewayNotification.content(null);
        assertEquals(UiState.Banner.STARTING, c.banner);
        assertFalse(c.pauseAction);
    }

    @Test public void servingShowsCountsAndPause() {
        GatewayNotification.Content c = GatewayNotification.content(GatewayPresenter.present(serving(), PairingProgress.IDLE));
        assertEquals(UiState.Banner.SERVING, c.banner);
        assertEquals(1284, c.relayed);
        assertEquals(12, c.direct); // only answered (2xx) direct runs count as served
        assertEquals(1, c.models);
        assertTrue(c.pauseAction);
    }

    @Test public void pausedHasNoPauseAction() {
        GatewayInput in = serving();
        in.servingEnabled = false; in.serviceRunning = false; in.coreRunning = false; in.link = null; in.direct = null; in.models.clear();
        GatewayNotification.Content c = GatewayNotification.content(GatewayPresenter.present(in, PairingProgress.IDLE));
        assertEquals(UiState.Banner.PAUSED, c.banner);
        assertFalse(c.pauseAction);
        assertEquals(0, c.relayed + c.direct);
    }

    @Test public void directCardSplitsDirectAndRelayed() {
        UiState s = GatewayPresenter.present(serving(), PairingProgress.IDLE);
        assertEquals(12, s.direct.served);
        assertEquals(1284, s.direct.relayed);
        GatewayInput local = serving();
        local.link = null;
        assertEquals(-1, GatewayPresenter.present(local, PairingProgress.IDLE).direct.relayed);
    }
}
