// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import dev.kinherd.app.config.GatewayConfig;
import dev.kinherd.app.model.Revocations;
import dev.kinherd.app.security.HubLease;
import dev.kinherd.app.trust.RevocationListTest;
import dev.kinherd.app.trust.TestKeys;

import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.After;
import org.junit.Test;

import java.util.concurrent.atomic.AtomicInteger;

/**
 * Android in HTTP registration mode (a "hub" block without the WebSocket link) applies a fetched revocation list as
 * over WebSocket, and an older hub's 403 on GET /v1/revocations never ends the local token lease (docs/REVOCATION.md).
 */
public class HttpModeRevocationsTest {
    static final long H = 3600_000L;
    final AtomicInteger reloads = new AtomicInteger();

    @After public void tearDown() { GatewayCore.revocationsReload = null; }

    static GatewayConfig cfg() throws Exception {
        JSONObject hub = new JSONObject().put("url", "https://hub.example.com:8443").put("token", "n".repeat(40)).put("certSha256", "b".repeat(64))
                .put("transport", "https");
        JSONObject o = new JSONObject().put("keystore_password", "pw").put("role", "node").put("hub", hub)
                .put("trustedPublishers", new JSONArray().put(new JSONObject(TestKeys.configEntry())));
        return GatewayConfig.parse(o.toString(), "TV");
    }

    @Test public void fetchedListIsAppliedAndReloadsTheCore() throws Exception {
        GatewayConfig cfg = cfg();
        assertTrue(GatewayCore.pairingId(cfg, null).startsWith("https://hub.example.com:8443#"));
        Revocations revs = new Revocations(null, GatewayCore.pairingId(cfg, null));
        HubLease lease = new HubLease(null, 24 * H, "p");
        GatewayCore.revocationsReload = reloads::incrementAndGet;
        long now = System.currentTimeMillis();
        String list = RevocationListTest.list(TestKeys.SEED, 2, now - H, now + 24 * H, "[{\"id\":\"clip\",\"version\":\"*\"}]", "");
        GatewayCore.revocationsFetched(revs, cfg, lease, 200, new JSONObject().put("published", true).put("list", new JSONObject(list)).toString());
        assertEquals(1, reloads.get());
        assertEquals(2, revs.list().serial);
        assertTrue(revs.revoked("clip", "7", null));
        assertTrue(lease.untilMs() > now);
        GatewayCore.revocationsFetched(revs, cfg, lease, 200, new JSONObject().put("published", true).put("list", new JSONObject(list)).toString());
        assertEquals("the same list again only confirms it", 1, reloads.get());
    }

    @Test public void anOlderHubs403IsNoListSupportNotARevocation() throws Exception {
        GatewayConfig cfg = cfg();
        Revocations revs = new Revocations(null, "p");
        HubLease lease = new HubLease(null, 24 * H, "p");
        long now = System.currentTimeMillis();
        lease.confirm(now);
        String oldHub = "{\"error\":{\"code\":\"forbidden\",\"message\":\"node keys may only use node endpoints\"}}";
        Revocations.Outcome o = revs.answer(403, oldHub, lease, cfg.trustedPublishers, now);
        assertNull(o.error);
        assertNull("lease kept", lease.refused(now));
        assertNull("no rule from an older hub", revs.otherOwnersRefused(cfg.trustedPublishers, now, 24 * H));
        revs.answer(404, null, lease, cfg.trustedPublishers, now);
        assertNull(lease.refused(now));
        // once the hub has said it publishes lists, its 403 ends the lease; a 401 always does
        revs.setHubPublishes();
        revs.answer(403, null, lease, cfg.trustedPublishers, now);
        assertTrue(lease.refused(now).contains("revoked"));
        HubLease other = new HubLease(null, 24 * H, "p");
        other.confirm(now);
        new Revocations(null, "q").answer(401, null, other, cfg.trustedPublishers, now);
        assertTrue(other.refused(now).contains("revoked"));
    }
}
