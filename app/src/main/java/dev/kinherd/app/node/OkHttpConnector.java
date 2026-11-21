// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app.node;

import dev.kinherd.app.peer.HttpsPeerTransport;

import java.security.GeneralSecurityException;
import java.util.concurrent.TimeUnit;

import javax.net.ssl.SSLContext;
import javax.net.ssl.TrustManager;
import javax.net.ssl.X509TrustManager;

import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;

/**
 * {@link HubLink.Connector} over OkHttp's WebSocket. TLS: the system trust store with normal host-name verification
 * (a public certificate, e.g. Cloudflare in front of the hub), or, with {@link HubEndpoint#certSha256}, only the
 * pinned leaf certificate (a self-hosted hub; the pin is the identity, so the host name is not checked). OkHttp sends
 * a ping every {@value #PING_SECONDS} s, so a dead connection (NAT timeout, Wi-Fi gone) fails within about that long.
 * Connections use the process default network, so a node keeps working on mobile data.
 */
public final class OkHttpConnector implements HubLink.Connector {
    public static final int PING_SECONDS = 20;

    private final OkHttpClient base;
    private final String userAgent;

    public OkHttpConnector(String appVersion) {
        base = new OkHttpClient.Builder().connectTimeout(10, TimeUnit.SECONDS).readTimeout(0, TimeUnit.SECONDS)
                .writeTimeout(30, TimeUnit.SECONDS).pingInterval(PING_SECONDS, TimeUnit.SECONDS).retryOnConnectionFailure(false)
                .followRedirects(false).followSslRedirects(false).build();
        userAgent = "aigateway-node/" + appVersion;
    }

    /** An HTTP client for the hub's REST endpoints with the link's TLS rules (system trust, or the pinned leaf). */
    public static OkHttpClient httpClient(HubEndpoint hub) {
        OkHttpClient c = new OkHttpClient.Builder().connectTimeout(15, TimeUnit.SECONDS).readTimeout(60, TimeUnit.SECONDS)
                .followRedirects(false).followSslRedirects(false).build();
        return pinnedClient(c, hub);
    }

    private OkHttpClient client(HubEndpoint hub) { return pinnedClient(base, hub); }

    /** {@code base}, accepting only {@code hub}'s pinned leaf certificate when it has one (else unchanged). */
    public static OkHttpClient pinnedClient(OkHttpClient base, HubEndpoint hub) {
        if (hub.certSha256 == null) return base;
        try {
            X509TrustManager tm = HttpsPeerTransport.pinned(hub.certSha256);
            SSLContext ctx = SSLContext.getInstance("TLS");
            ctx.init(null, new TrustManager[]{tm}, null);
            return base.newBuilder().sslSocketFactory(ctx.getSocketFactory(), tm).hostnameVerifier((h, s) -> true).build();
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException("TLS setup failed: " + e.getMessage(), e);
        }
    }

    @Override public HubLink.Socket open(HubEndpoint hub, HubLink.Events events) {
        Request req = new Request.Builder().url(hub.url).header("Authorization", "Bearer " + hub.token).header("User-Agent", userAgent).build();
        Sock sock = new Sock();
        sock.ws = client(hub).newWebSocket(req, new WebSocketListener() {
            @Override public void onOpen(WebSocket ws, Response r) { sock.ws = ws; sock.open = true; events.opened(sock); }
            @Override public void onMessage(WebSocket ws, String text) { events.text(sock, text); }
            @Override public void onClosing(WebSocket ws, int code, String reason) {
                ws.close(1000, null);
                events.closed(sock, code, reason);
            }
            @Override public void onClosed(WebSocket ws, int code, String reason) { events.closed(sock, code, reason); }
            @Override public void onFailure(WebSocket ws, Throwable t, Response r) {
                String msg = t.getMessage() == null ? t.getClass().getSimpleName() : t.getClass().getSimpleName() + ": " + t.getMessage();
                events.failed(sock, msg, r == null ? 0 : r.code());
            }
        });
        return sock;
    }

    /**
     * GET {@code https://host[:port]/healthz} of {@code ep} with its TLS rules (the pin when it has one) and no token;
     * reachable = HTTP 200 within {@value #PROBE_SECONDS} s.
     */
    @Override public void probe(HubEndpoint ep, HubLink.Probe done) {
        OkHttpClient c = pinnedClient(base.newBuilder().connectTimeout(PROBE_SECONDS, TimeUnit.SECONDS).readTimeout(PROBE_SECONDS, TimeUnit.SECONDS)
                .pingInterval(0, TimeUnit.SECONDS).build(), ep);
        Request req = new Request.Builder().url(ep.httpBase() + "/healthz").header("User-Agent", userAgent).build();
        c.newCall(req).enqueue(new okhttp3.Callback() {
            @Override public void onFailure(okhttp3.Call call, java.io.IOException e) { done.result(false); }
            @Override public void onResponse(okhttp3.Call call, Response r) { try (Response x = r) { done.result(x.code() == 200); } }
        });
    }

    public static final int PROBE_SECONDS = 3;

    private static final class Sock implements HubLink.Socket {
        volatile WebSocket ws;
        volatile boolean open;
        @Override public boolean send(String text) { WebSocket w = ws; return w != null && w.send(text); }
        /** Before the upgrade completed (e.g. a LAN dial that hangs) the call is cancelled outright. */
        @Override public void close(int code, String reason) { WebSocket w = ws; if (w != null) { if (open) w.close(code, reason); else w.cancel(); } }
    }
}
