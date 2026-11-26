// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;

import dev.kinherd.app.model.Revocations;
import dev.kinherd.app.net.HttpBodies;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.HubLink;
import dev.kinherd.app.node.OkHttpConnector;
import dev.kinherd.app.recipe.RecipeManager;

import org.json.JSONObject;

import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;

import okhttp3.Request;
import okhttp3.Response;

/**
 * The Android glue of signed revocation lists (docs/REVOCATION.md). The hub's {@code revocations} frames, and
 * {@code GET /v1/revocations} asked after every welcome and every {@code revocationFetchMinutes}, go to the core's
 * {@link Revocations}. A newer list reloads the core, which moves what it names to quarantine before anything loads
 * and drops the revoked recipes' tweaks. Each answer from the hub also renews (200) or ends (401/403) the lease of
 * local bearer tokens. Runs on the recipe worker, after any trust frame that came first.
 */
final class AndroidRevocations implements RecipeManager.RevocationHandler {
    private static final long RELOAD_WAIT_MS = 2 * 60_000L;

    private final Context app;
    private final ScheduledExecutorService worker;
    private long scheduledEveryMs; // guarded by this
    private java.util.concurrent.ScheduledFuture<?> schedule;

    AndroidRevocations(Context app, ScheduledExecutorService worker) { this.app = app; this.worker = worker; }

    @Override public void frame(String text) {
        try {
            JSONObject o = new JSONObject(text);
            Object list = o.opt("list");
            GatewayCore c = CoreHolder.current();
            if (c != null && c.revocations != null) c.revocations.setHubPublishes(); // the hub only sends lists once it publishes them
            take(list == null || list == JSONObject.NULL ? null : list.toString(), "pushed");
        } catch (Exception e) {
            CoreHolder.log(app).line("bad revocations frame: " + e.getMessage());
        }
    }

    @Override public void welcomed(HubLink link) {
        try { worker.execute(this::fetch); } catch (java.util.concurrent.RejectedExecutionException ignored) {}
        GatewayCore c = CoreHolder.current();
        long every = c == null ? Revocations.DEFAULT_FETCH_MS : c.config.revocationFetchMs;
        synchronized (this) {
            if (every == scheduledEveryMs) return; // once per process, and again (the old one cancelled) when the setting changes
            if (schedule != null) schedule.cancel(false);
            scheduledEveryMs = every;
            try { schedule = worker.scheduleWithFixedDelay(this::fetch, every, every, TimeUnit.MILLISECONDS); }
            catch (java.util.concurrent.RejectedExecutionException ignored) { schedule = null; }
        }
    }

    /** GET /v1/revocations with the node token. */
    void fetch() {
        GatewayCore c = CoreHolder.current();
        if (c == null || c.config.hubLink == null) return;
        HubEndpoint h = c.config.hubLink;
        Request req = new Request.Builder().url(h.httpBase() + "/v1/revocations").header("Authorization", "Bearer " + h.token)
                .header("Accept", "application/json").build();
        try (Response r = OkHttpConnector.httpClient(h).newCall(req).execute()) {
            if (r.code() == 401 || r.code() == 403) { if (c.lease != null) c.lease.revoke(); return; }
            if (r.code() == 404) return; // a hub from before revocation lists
            if (r.code() != 200) return;
            if (c.lease != null) c.lease.confirm(System.currentTimeMillis());
            JSONObject o = new JSONObject(HttpBodies.utf8(r.body(), HttpBodies.MAX_JSON));
            if (o.optBoolean("published", false) && c.revocations != null) c.revocations.setHubPublishes();
            Object list = o.opt("list");
            take(list == null || list == JSONObject.NULL ? null : list.toString(), "fetched");
        } catch (Exception e) {
            // offline: the max age decides
        }
    }

    private void take(String list, String how) {
        GatewayCore c = CoreHolder.current();
        if (c == null || c.revocations == null) return;
        Revocations.Outcome o = c.revocations.accept(list, c.config.trustedPublishers, System.currentTimeMillis());
        GatewayLog log = CoreHolder.log(app);
        if (o.error != null) { log.line("revocation list (" + how + ") refused: " + o.error); return; }
        if (!o.changed) return;
        log.line(o.log);
        try {
            CoreHolder.recipes(app).store().dropRevoked(c.revocations.list(), System.currentTimeMillis());
            CoreHolder.reload(app); // the new core quarantines what the list names before anything loads
            CoreHolder.awaitReplaced(c, RELOAD_WAIT_MS);
        } catch (Exception e) {
            log.line("revocation list applied, core reload failed: " + e);
        }
    }
}
