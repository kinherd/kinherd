// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

import android.content.Context;
import android.graphics.Bitmap;
import android.net.ConnectivityManager;
import android.net.LinkProperties;
import android.net.Network;

import java.io.Closeable;
import java.io.IOException;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;

/**
 * Runs models on the nearest Kinherd:
 * <ol>
 *   <li>the gateway app on this device, over Binder IPC (if installed, verified genuine by its signing certificate and
 *       permission declaration, permitted, and it offers the model);</li>
 *   <li><b>direct</b>: on Wi-Fi / Ethernet, the hub's {@code POST /v1/route} names nearby model nodes with single-use
 *       tickets; each is tried with a short connect timeout and TLS pinned to the node certificate the hub reported
 *       (docs/DIRECT.md; {@link Builder#direct(boolean)});</li>
 *   <li><b>relay</b>: the configured hub (and fail-over hubs), in order, over HTTPS: a public-certificate hub with the
 *       system trust store ({@link Builder#addHub(String, String)}), a LAN gateway with its pinned self-signed
 *       certificate;</li>
 *   <li>the app's {@link Fallback};</li>
 * </ol>
 * otherwise {@link GatewayUnavailableException}. The chosen path is cached per model and dropped when it fails or the
 * network changes. Thread-safe; {@link #run} and {@link #models} block, so call them off the main thread.
 *
 * <pre>
 * GatewayClient gw = GatewayClient.builder(context)
 *         .addHub("https://hub.example.com", token)                // the hub is the only gateway a client knows
 *         .requireVersion("clip-l14-336", "1")
 *         .fallback((id, bmp) -&gt; Result.ofEmbedding(id, "1", localClip.embed(bmp), "app-cpu"))
 *         .build();
 * Result r = gw.run("clip-l14-336", bitmap);
 * </pre>
 */
public final class GatewayClient implements Closeable {
    /**
     * The hub's own limit on one relayed run, routing included: {@code timeouts.requestSec}, 60 s by default
     * (docs/SERVER.md). After it the hub answers with an error and refunds; it cannot answer later than its
     * {@code timeouts.writeSec} (95 s by default, below Cloudflare's 100 s).
     */
    public static final int HUB_REQUEST_TIMEOUT_MS = 60_000;
    /**
     * Read timeout of a relayed run (at least this, whatever {@link Builder#timeouts} says): longer than the hub's
     * request limit with a margin that also covers its write limit, so the client always gets the hub's final answer
     * instead of giving up while the hub is still running (and may charge) the request.
     */
    public static final int RELAY_READ_MS = HUB_REQUEST_TIMEOUT_MS + 40_000;

    private final Router router;
    private final ConnectivityManager cm;
    private final ConnectivityManager.NetworkCallback netCallback;

    private GatewayClient(Router router, ConnectivityManager cm, java.util.concurrent.atomic.AtomicReference<DirectClient.LocalNet> lan) {
        this.router = router;
        this.cm = cm;
        if (cm == null) { netCallback = null; return; }
        try { lan.set(localNet(cm.getLinkProperties(cm.getActiveNetwork()))); } catch (RuntimeException ignored) {}
        netCallback = new ConnectivityManager.NetworkCallback() {
            private Network last;
            private List<String> lastAddrs;

            @Override public void onAvailable(Network n) { changed(n, lastAddrs); }

            @Override public void onLost(Network n) { lan.set(DirectClient.LocalNet.NONE); changed(null, null); }

            @Override public void onLinkPropertiesChanged(Network n, LinkProperties lp) {
                lan.set(localNet(lp));
                List<String> a = new ArrayList<>();
                for (android.net.LinkAddress la : lp.getLinkAddresses()) a.add(la.toString());
                changed(n, a);
            }

            private synchronized void changed(Network n, List<String> addrs) {
                if (Objects.equals(n, last) && Objects.equals(addrs, lastAddrs)) return;
                boolean first = last == null && lastAddrs == null && n != null;
                last = n;
                lastAddrs = addrs;
                if (!first) router.invalidateAll(); // the initial callback after registering is not a change
            }
        };
        cm.registerDefaultNetworkCallback(netCallback);
    }

    public static Builder builder(Context context) { return new Builder(context); }

    /** The private IPv4 addresses and their prefixes of a network, for {@code POST /v1/route}; NONE when it has none. */
    static DirectClient.LocalNet localNet(LinkProperties lp) {
        if (lp == null) return DirectClient.LocalNet.NONE;
        List<String> addrs = new ArrayList<>(), subnets = new ArrayList<>();
        for (android.net.LinkAddress la : lp.getLinkAddresses()) {
            java.net.InetAddress a = la.getAddress();
            if (!(a instanceof java.net.Inet4Address) || !a.isSiteLocalAddress()) continue; // RFC 1918 only (no mobile data, no link-local)
            addrs.add(a.getHostAddress());
            subnets.add(subnet(a.getAddress(), la.getPrefixLength()));
        }
        return addrs.isEmpty() ? DirectClient.LocalNet.NONE : new DirectClient.LocalNet(addrs, subnets);
    }

    /** {@code 192.0.2.78}, 24 → {@code 192.0.2.0/24}. */
    static String subnet(byte[] ipv4, int prefix) {
        int p = Math.max(0, Math.min(32, prefix));
        long a = ((ipv4[0] & 0xffL) << 24) | ((ipv4[1] & 0xffL) << 16) | ((ipv4[2] & 0xffL) << 8) | (ipv4[3] & 0xffL);
        a &= p == 0 ? 0 : (0xffffffffL << (32 - p)) & 0xffffffffL;
        return ((a >> 24) & 0xff) + "." + ((a >> 16) & 0xff) + "." + ((a >> 8) & 0xff) + "." + (a & 0xff) + "/" + p;
    }

    /** Runs {@code modelId} on {@code bitmap} via the nearest working path. Blocking. */
    public Result run(String modelId, Bitmap bitmap) throws IOException {
        Objects.requireNonNull(bitmap, "bitmap");
        return router.run(modelId, bitmap);
    }

    /** Models offered by all reachable gateways, nearest first (each model once). Blocking. */
    public List<ModelInfo> models() throws IOException { return router.models(); }

    /** Path cached for {@code modelId} by an earlier successful run, or null. */
    public Path cachedPath(String modelId) { return router.cachedPath(modelId); }

    /** Forgets cached paths and model lists (done automatically on network changes). */
    public void invalidate() { router.invalidateAll(); }

    /** Unbinds from the gateway app and stops watching the network. */
    @Override public void close() {
        if (cm != null && netCallback != null) try { cm.unregisterNetworkCallback(netCallback); } catch (Exception ignored) {}
        router.close();
    }

    /** Configures a {@link GatewayClient}. */
    public static final class Builder {
        private final Context ctx;
        private final List<String[]> lans = new ArrayList<>();
        private final Map<String, String> versions = new LinkedHashMap<>();
        private Fallback fallback;
        private boolean ipc = true;
        private final List<String> signerPins = new ArrayList<>();
        private int connectMs = 3_000, readMs = 30_000, directConnectMs = 300;
        private long callDeadlineMs = Router.DEFAULT_CALL_DEADLINE_MS;
        private boolean direct = true;
        private String routing;
        private Double maxPrice;

        private Builder(Context ctx) { this.ctx = Objects.requireNonNull(ctx, "context").getApplicationContext(); }

        /**
         * The home's hub: the one gateway a client configures. The hub routes to its model nodes (TV, Pi, …) itself;
         * clients never address nodes, which refuse client tokens. Same as {@link #addLan}; call it once.
         */
        public Builder addHub(String url, String token, String certPem) { return addLan(url, token, certPem); }

        /**
         * The home's hub with a <b>public</b> certificate (e.g. {@code https://hub.example.com} behind Cloudflare):
         * the system trust store and host-name verification apply, nothing is pinned. Same-device IPC still comes
         * first, so an app on the phone keeps using the phone's own models without a round trip.
         */
        public Builder addHub(String url, String token) { return addLan(url, token, null); }

        /**
         * Adds a LAN gateway (a hub), tried in the order added. Prefer {@link #addHub}; a second hub only makes sense as
         * a fail-over. Never add a model node here: nodes answer client tokens with 403. {@code url} is {@code https://<ip>:<port>}; {@code certPem} is
         * the gateway's self-signed certificate (the only certificate trusted for it; its SAN must contain the IP), or
         * null for a gateway with a public certificate (system trust store).
         */
        public Builder addLan(String url, String token, String certPem) {
            lans.add(new String[]{url, token, certPem});
            return this;
        }

        /** Last resort when no gateway can run the model. */
        public Builder fallback(Fallback fallback) { this.fallback = fallback; return this; }

        /** Only use gateways whose {@code modelId} has exactly {@code version} (checked on listing and on each result). */
        public Builder requireVersion(String modelId, String version) {
            versions.put(Objects.requireNonNull(modelId), Objects.requireNonNull(version));
            return this;
        }

        /**
         * SHA-256 of the gateway app's signing certificate (64 hex digits, colons allowed), e.g. from
         * {@code apksigner verify --print-certs gateway.apk}. Same-device IPC is used only if the installed
         * {@code dev.kinherd.app} carries this certificate. Without a pin, the gateway must be signed by the same key
         * as this app. Call it more than once (or use {@link #gatewaySigners}) to accept several certificates, e.g. a
         * development key and the release key: IPC is used when the gateway carries any of them.
         */
        public Builder gatewaySigner(String sha256Hex) {
            String p = GatewayVerifier.normalizePin(sha256Hex);
            if (!signerPins.contains(p)) signerPins.add(p);
            return this;
        }

        /** Accept any of these gateway signing certificates (SHA-256 hex each); see {@link #gatewaySigner}. */
        public Builder gatewaySigners(String... sha256Hex) {
            for (String h : sha256Hex) gatewaySigner(h);
            return this;
        }

        /** Use the same-device gateway app (default true). */
        public Builder ipc(boolean enabled) { this.ipc = enabled; return this; }

        /**
         * Connect (and IPC bind) timeout and read (IPC call, direct node) timeout. Defaults 3 s and 30 s. A relayed run
         * waits at least {@link #RELAY_READ_MS} for the hub's answer, whatever {@code readMs} is.
         */
        public Builder timeouts(int connectMs, int readMs) {
            if (connectMs <= 0 || readMs <= 0) throw new IllegalArgumentException("timeouts must be positive");
            this.connectMs = connectMs; this.readMs = readMs;
            return this;
        }

        /**
         * Direct connections to model nodes on the same LAN (default true; docs/DIRECT.md). Needs a hub with
         * {@code POST /v1/route} (the home-server hub); without one the client notices once and keeps using the relay.
         */
        public Builder direct(boolean enabled) { this.direct = enabled; return this; }

        /**
         * Marketplace preference for the hub's choice of node: {@code "cheapest"},
         * {@code "fastest"} or {@code "balanced"}. Sent as {@code preference} on {@code /v1/route} and {@code X-Routing}
         * on relayed runs. Default: the key's own setting.
         */
        public Builder routing(String preference) {
            if (!"cheapest".equals(preference) && !"fastest".equals(preference) && !"balanced".equals(preference))
                throw new IllegalArgumentException("routing must be cheapest, fastest or balanced");
            this.routing = preference;
            return this;
        }

        /**
         * Highest price per request in credits ({@code maxPrice} on {@code /v1/route}, {@code X-Max-Price} on relayed
         * runs). A hub that has nothing that cheap answers 402 {@code max_price_exceeded}
         * ({@link PaymentRequiredException}). Default: the key's own limit.
         */
        public Builder maxPrice(double credits) {
            if (!(credits >= 0) || Double.isInfinite(credits)) throw new IllegalArgumentException("maxPrice must be a non-negative number");
            this.maxPrice = credits;
            return this;
        }

        /**
         * Overall limit of one {@link GatewayClient#run} call (default 150 s): no remote attempt starts that could end
         * after it; the fallback still runs. Must leave room for one relayed run (connect timeout plus
         * {@link #RELAY_READ_MS}).
         */
        public Builder callDeadline(long ms) {
            if (ms <= 0) throw new IllegalArgumentException("deadline must be positive");
            this.callDeadlineMs = ms;
            return this;
        }

        /** Connect timeout per direct candidate (default 300 ms: a LAN node answers far sooner, a blocked one never). */
        public Builder directConnectTimeout(int ms) {
            if (ms <= 0) throw new IllegalArgumentException("timeout must be positive");
            this.directConnectMs = ms;
            return this;
        }

        /** @throws IllegalArgumentException for a bad URL, short token, unparsable certificate or too short a deadline */
        public GatewayClient build() {
            if (!lans.isEmpty() && callDeadlineMs < (long) connectMs + RELAY_READ_MS)
                throw new IllegalArgumentException("callDeadline must be at least connect timeout + " + RELAY_READ_MS / 1000 + " s (one relayed run)");
            List<Transport> ts = new ArrayList<>();
            if (ipc) ts.add(new IpcTransport(ctx, new ArrayList<>(signerPins), connectMs, readMs));
            List<DirectClient.Hub> hubs = new ArrayList<>();
            for (String[] l : lans) {
                HttpsTransport h = new HttpsTransport(l[0], l[1], l[2], connectMs, readMs);
                h.market(routing, maxPrice);
                ts.add(h);
                hubs.add(new DirectClient.Hub() {
                    @Override public String label() { return h.label(); }
                    @Override public String route(String body) throws IOException { return h.route(body); }
                });
            }
            java.util.concurrent.atomic.AtomicReference<DirectClient.LocalNet> lan = new java.util.concurrent.atomic.AtomicReference<>(DirectClient.LocalNet.NONE);
            DirectClient dc = direct && !hubs.isEmpty()
                    ? new DirectClient(hubs, new DirectHttps(), HttpsTransport::jpeg, lan::get, System::currentTimeMillis, directConnectMs, readMs,
                    new DirectClient.Market(routing, maxPrice)) : null;
            Router r = new Router(ts, dc, fallback, versions, System::currentTimeMillis, 30_000, 30_000, 5 * 60_000, callDeadlineMs);
            return new GatewayClient(r, ctx.getSystemService(ConnectivityManager.class), lan);
        }
    }
}
