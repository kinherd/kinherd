// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.ui;

import android.os.Handler;
import android.os.HandlerThread;

import androidx.lifecycle.LiveData;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.util.Map;
import java.util.function.Consumer;

/**
 * This node's marketplace data ({@link Market.State}) as LiveData: fetched from the hub off the main thread when
 * first observed, then every {@link #PERIOD_MS} while observed, and on {@link #refresh} (pull-to-refresh, the
 * card's Refresh button). The last good result is cached in memory for the process, so screens open with data;
 * a failed refresh keeps it, marked stale. Nothing runs while no screen observes it.
 */
public final class MarketRepository extends LiveData<Market.State> {
    static final long PERIOD_MS = 3 * 60_000L;
    /** A refresh sooner than this after the last one reuses it (screens re-subscribing, quick pulls). */
    static final long MIN_GAP_MS = 10_000L;

    /** The hub calls, done by the app (it holds the node token and the hub's TLS pin). Called off the main thread. */
    public interface Hub {
        /** Https base of the linked hub, or null when not linked. */
        String base();
        /** This node's name on the hub (from the welcome), or null before the first welcome. */
        String node();
        /** {@code GET base+path} with the node key → {@link Response}. */
        Response get(String path) throws IOException;
        Response put(String path, String jsonBody) throws IOException;
    }

    public static final class Response {
        public final int code;
        public final String body;
        public Response(int code, String body) { this.code = code; this.body = body; }
    }

    private static volatile MarketRepository instance;
    private final Handler worker;
    private final Runnable tick = this::tick;
    private volatile Hub hub;
    private volatile boolean active;
    private volatile long lastFetchMs;
    private volatile Market.State fixed;

    private MarketRepository() {
        HandlerThread t = new HandlerThread("ui-market");
        t.start();
        worker = new Handler(t.getLooper());
    }

    public static MarketRepository get() {
        MarketRepository m = instance;
        if (m == null) synchronized (MarketRepository.class) {
            if (instance == null) instance = new MarketRepository();
            m = instance;
        }
        return m;
    }

    /** Where the data comes from (set once by the activity). */
    public void install(Hub h) { hub = h; fixed = null; }

    /** Debug preview: a fixed state, no network. */
    public void installFixed(Market.State s) { fixed = s; postValue(s); }

    /** Fetch now (skipped if one finished in the last few seconds unless {@code force}). */
    public void refresh(boolean force) {
        worker.post(() -> {
            if (force || System.currentTimeMillis() - lastFetchMs > MIN_GAP_MS) tick();
        });
    }

    @Override protected void onActive() {
        active = true;
        refresh(false);
    }

    @Override protected void onInactive() {
        active = false;
        worker.removeCallbacks(tick);
    }

    private void tick() {
        worker.removeCallbacks(tick);
        if (fixed != null) { postValue(fixed); return; }
        Hub h = hub;
        if (h != null) postValue(fetch(h, getValue()));
        lastFetchMs = System.currentTimeMillis();
        if (active) worker.postDelayed(tick, PERIOD_MS);
    }

    /** One fetch: listings, then today's earnings (only with a marketplace; a failure there keeps the listings). */
    static Market.State fetch(Hub h, Market.State prev) {
        String base = h.base(), node = h.node();
        if (base == null) return Market.State.NOT_LINKED;
        if (node == null) // linked, not welcomed yet: nothing to filter by
            return prev != null && prev.fetchedAtMs > 0 ? prev.with(Market.Status.OFFLINE, "not connected") : loading(base);
        try {
            Response l = h.get("/v1/listings");
            if (l.code == 401 || l.code == 403) return new Market.State(Market.Status.FORBIDDEN, base, node, null, null, 0, error(l), 0);
            if (l.code != 200) throw new IOException("HTTP " + l.code + " " + error(l));
            Map<String, Market.Listing> listings = Market.parseListings(l.body, node);
            boolean off = Market.marketOff(l.body);
            Map<String, Market.Today> today = null;
            if (!off) try {
                Response e = h.get("/v1/earnings?days=1");
                if (e.code == 200) today = Market.parseEarnings(e.body, node);
            } catch (IOException | JSONException ignored) {} // listings without today's numbers
            if (today == null && !off && prev != null && node.equals(prev.node)) today = prev.today;
            return new Market.State(Market.Status.OK, base, node, listings, today, System.currentTimeMillis(), null,
                    Market.feePercent(l.body), off);
        } catch (IOException | JSONException | RuntimeException e) {
            String why = e.getMessage() == null ? e.getClass().getSimpleName() : e.getMessage();
            if (prev != null && prev.fetchedAtMs > 0 && node.equals(prev.node) && base.equals(prev.hubBase)) return prev.with(Market.Status.OFFLINE, why);
            return new Market.State(Market.Status.OFFLINE, base, node, null, null, 0, why, 0);
        }
    }

    private static Market.State loading(String base) { return new Market.State(Market.Status.LOADING, base, null, null, null, 0, null, 0); }

    private static String error(Response r) {
        try { return new JSONObject(r.body).optJSONObject("error").optString("message"); } catch (Exception e) { return ""; }
    }

    /**
     * {@code PUT /v1/listings} for this node × {@code model} (the node's own key may change its listings), then a
     * refresh. Only what is given changes: a price of -1 and null leave the rest as it is. {@code done} gets null on
     * success, {@link #FORBIDDEN}, {@link #FIXED_PRICES} (saved, without the price) or the hub's reason; it runs on the worker thread.
     */
    public void update(String model, long priceMicro, String visibility, Boolean enabled, Consumer<String> done) {
        worker.post(() -> {
            String err = fixed != null ? null : put(hub, model, priceMicro, visibility, enabled); // preview: pretend
            done.accept(err);
            if ((err == null || FIXED_PRICES.equals(err)) && fixed == null) tick();
        });
    }

    static final String FORBIDDEN = "FORBIDDEN", FIXED_PRICES = "FIXED_PRICES";

    static String put(Hub h, String model, long priceMicro, String visibility, Boolean enabled) {
        if (h == null || h.base() == null || h.node() == null) return "not connected to the hub";
        try {
            JSONObject b = new JSONObject().put("node", h.node()).put("model", model);
            if (priceMicro >= 0) b.put("price", Market.toJson(priceMicro));
            if (visibility != null) b.put("visibility", visibility);
            if (enabled != null) b.put("enabled", enabled.booleanValue());
            Response r = h.put("/v1/listings", b.toString());
            if (r.code == 200) return priceMicro >= 0 && Market.storedPrice(r.body, priceMicro) != priceMicro ? FIXED_PRICES : null;
            if (r.code == 401 || r.code == 403) return FORBIDDEN;
            String why = error(r);
            // A refusal is the hub's own sentence, without the place in the list that was sent.
            return r.code == 400 && !why.isEmpty() ? why.replaceFirst("^listings\\[0]: ", "") : "HTTP " + r.code + ": " + why;
        } catch (IOException | JSONException e) {
            return e.getMessage() == null ? e.getClass().getSimpleName() : e.getMessage();
        }
    }
}
