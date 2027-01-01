// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import dev.kinherd.app.model.PackageInstaller;
import dev.kinherd.app.net.HttpBodies;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.NodeProtocol;
import dev.kinherd.app.node.OkHttpConnector;

import java.io.IOException;
import java.util.Collection;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.TimeUnit;
import java.util.function.Supplier;

import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;

/**
 * Everything the app asks its hub over HTTPS besides the link: recipes, revocation lists, publisher keys, packages,
 * the marketplace and app updates. One OkHttp client for the process. Each request goes to the address the link is on
 * now, then to the hub's other LAN addresses, then to the address the node was paired with, each with that address's
 * TLS rules; the first success answers it.
 */
final class HubHttp implements PackageInstaller.Hub {
    private static final MediaType JSON = MediaType.get("application/json");
    private static final int SMALL_READ_S = 20, STREAM_READ_S = 120;

    private static final OkHttpClient BASE = new OkHttpClient.Builder().followRedirects(false).followSslRedirects(false).build();
    private static final Map<String, OkHttpClient> PINNED = new ConcurrentHashMap<>(); // certSha256 → BASE with that pin

    /** An HTTP answer, read whole. */
    static final class Answer {
        final int code;
        final String body;
        Answer(int code, String body) { this.code = code; this.body = body; }
    }

    /** Reads an answer and closes it. An IOException here sends the request to the next address. */
    interface Use<T, X extends Exception> { T read(Response r) throws IOException, X; }

    private final HubEndpoint hub;
    private final Supplier<HubEndpoint> active;
    private final Supplier<List<NodeProtocol.LanEndpoint>> lan;

    HubHttp(HubEndpoint hub, Supplier<HubEndpoint> active, Supplier<List<NodeProtocol.LanEndpoint>> lan) {
        this.hub = hub; this.active = active; this.lan = lan;
    }

    /** The hub {@code c} is linked to. */
    static HubHttp of(GatewayCore c) throws IOException {
        if (c == null || c.hubLink == null) throw new IOException("not linked to a hub");
        return new HubHttp(c.hubLink.hub(), c.hubLink::active, c.hubLink::lan);
    }

    Answer get(String path) throws IOException { return ask(path, new Request.Builder(), true, SMALL_READ_S, HubHttp::answer); }

    Answer put(String path, String json) throws IOException {
        return ask(path, new Request.Builder().put(RequestBody.create(json, JSON)), true, SMALL_READ_S, HubHttp::answer);
    }

    @Override public Response open(String path, long from, String etag) throws IOException {
        Request.Builder b = new Request.Builder().header("Accept-Encoding", "identity"); // byte positions must be the file's
        if (from > 0) b.header("Range", "bytes=" + from + "-").header("If-Range", "\"" + etag + "\"");
        return ask(path, b, true, STREAM_READ_S, r -> r);
    }

    /** GET of something the hub serves to anyone: the node token is not sent. */
    <T, X extends Exception> T getPublic(String path, Use<T, X> use) throws IOException, X {
        return ask(path, new Request.Builder(), false, STREAM_READ_S, use);
    }

    private static Answer answer(Response r) throws IOException {
        try (Response x = r) { return new Answer(x.code(), HttpBodies.utf8(x.body(), HttpBodies.MAX_JSON)); }
    }

    private <T, X extends Exception> T ask(String path, Request.Builder b, boolean token, int readSeconds, Use<T, X> use) throws IOException, X {
        Response refused = null; // a LAN address said no: that is the answer only when no later address gives one
        IOException last = null;
        for (HubEndpoint e : addresses()) {
            b.url(e.httpBase() + path);
            if (token) b.header("Authorization", "Bearer " + e.token);
            Response r;
            try { r = client(e, readSeconds).newCall(b.build()).execute(); }
            catch (IOException x) { last = x; continue; }
            if (refused != null) { refused.close(); refused = null; }
            if (!r.isSuccessful() && !e.url.equals(hub.url)) { refused = r; continue; }
            try { return use.read(r); }
            catch (IOException x) { last = x; }
        }
        if (refused != null) return use.read(refused);
        throw last;
    }

    private Collection<HubEndpoint> addresses() {
        Map<String, HubEndpoint> out = new LinkedHashMap<>();
        HubEndpoint now = active.get();
        out.put(now.url, now);
        for (NodeProtocol.LanEndpoint e : lan.get()) out.putIfAbsent(e.url, HubEndpoint.of(e.url, hub.token, e.certSha256));
        out.putIfAbsent(hub.url, hub);
        return out.values();
    }

    /** A LAN address answers within 3 s or is not there. */
    private OkHttpClient client(HubEndpoint e, int readSeconds) {
        OkHttpClient c = e.certSha256 == null ? BASE : PINNED.computeIfAbsent(e.certSha256, k -> OkHttpConnector.pinnedClient(BASE, e));
        return c.newBuilder().connectTimeout(e.url.equals(hub.url) ? 10 : 3, TimeUnit.SECONDS).readTimeout(readSeconds, TimeUnit.SECONDS).build();
    }
}
