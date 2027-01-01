// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;

import dev.kinherd.app.model.Revocations;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.recipe.RecipeManager;

import org.json.JSONObject;

import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;

/**
 * The Android glue of signed revocation lists (docs/REVOCATION.md). The hub's {@code revocations} frames, and
 * {@code GET /v1/revocations} asked after every welcome and every {@code revocationFetchMinutes}, go to the core's
 * {@link Revocations}. A newer list reloads the core, which moves what it names to quarantine before anything loads
 * and drops the revoked recipes' tweaks. Each answer from the hub also renews (200) or ends (401/403) the lease of
 * local bearer tokens. Runs on the lists thread, after any trust frame that came first.
 */
final class AndroidRevocations implements RecipeManager.RevocationHandler {
    private static final long RELOAD_WAIT_MS = 2 * 60_000L;

    private final Context app;
    private final ScheduledExecutorService lists;
    private long scheduledEveryMs; // guarded by this
    private java.util.concurrent.ScheduledFuture<?> schedule;

    AndroidRevocations(Context app, ScheduledExecutorService lists) { this.app = app; this.lists = lists; }

    @Override public void frame(String text) {
        try {
            JSONObject o = new JSONObject(text);
            Object list = o.opt("list");
            GatewayCore c = CoreHolder.await(RELOAD_WAIT_MS); // a recipe may be reloading it right now
            if (c == null || c.revocations == null) return;
            c.revocations.setHubPublishes(); // the hub only sends lists once it publishes them
            applied(c, c.revocations.accept(list == null || list == JSONObject.NULL ? null : list.toString(), c.config.trustedPublishers,
                    System.currentTimeMillis()), "pushed");
        } catch (Exception e) {
            CoreHolder.log(app).line("bad revocations frame: " + e.getMessage());
        }
    }

    @Override public void welcomed(HubLink link) {
        try { lists.execute(this::fetch); } catch (java.util.concurrent.RejectedExecutionException ignored) {}
        GatewayCore c = CoreHolder.current();
        long every = c == null ? Revocations.DEFAULT_FETCH_MS : c.config.revocationFetchMs;
        synchronized (this) {
            if (every == scheduledEveryMs) return; // once per process, and again (the old one cancelled) when the setting changes
            if (schedule != null) schedule.cancel(false);
            scheduledEveryMs = every;
            try { schedule = lists.scheduleWithFixedDelay(this::fetch, every, every, TimeUnit.MILLISECONDS); }
            catch (java.util.concurrent.RejectedExecutionException ignored) { schedule = null; }
        }
    }

    /** GET /v1/revocations with the node token. */
    void fetch() {
        try {
            GatewayCore c = CoreHolder.await(RELOAD_WAIT_MS);
            if (c == null || c.hubLink == null) return;
            HubEndpoint asked = c.hubLink.hub();
            HubHttp.Answer r = HubHttp.of(c).get("/v1/revocations");
            c = CoreHolder.await(RELOAD_WAIT_MS); // the core (and its lease) may have been replaced while the hub answered
            if (c == null || c.revocations == null || c.hubLink == null || !c.hubLink.hub().url.equals(asked.url)
                    || !c.hubLink.hub().token.equals(asked.token)) return;
            Revocations.Outcome o = c.revocations.answer(r.code, r.code == 200 ? r.body : null, c.lease, c.config.trustedPublishers, System.currentTimeMillis());
            applied(c, o, "fetched");
        } catch (Exception e) {
            // offline: the max age decides
        }
    }

    private void applied(GatewayCore c, Revocations.Outcome o, String how) {
        GatewayLog log = CoreHolder.log(app);
        if (o.error != null) { log.line("revocation list (" + how + ") refused: " + o.error); return; }
        if (!o.changed) return;
        log.line(o.log);
        try {
            CoreHolder.recipes(app).store().dropRevoked(c.revocations.list(), System.currentTimeMillis());
            if (CoreHolder.reload(app)) // the new core quarantines what the list names before anything loads
                CoreHolder.awaitReplaced(c, RELOAD_WAIT_MS);
        } catch (Exception e) {
            log.line("revocation list applied, core reload failed: " + e);
        }
    }
}
