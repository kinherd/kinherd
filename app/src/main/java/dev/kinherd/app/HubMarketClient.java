// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import java.io.IOException;
import java.util.concurrent.TimeUnit;

import dev.kinherd.app.net.HttpBodies;
import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.OkHttpConnector;
import dev.kinherd.app.ui.MarketRepository;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;

/**
 * The marketplace card's hub calls: the running core's hub link (URL, node token, TLS pin) over the same pinned
 * OkHttp client the recipe and package fetches use. Read-only use of the core; called off the main thread.
 */
final class HubMarketClient implements MarketRepository.Hub {
    private static final MediaType JSON = MediaType.get("application/json");
    private volatile OkHttpClient http;
    private volatile HubEndpoint httpFor;

    private static HubEndpoint endpoint() {
        GatewayCore c = CoreHolder.current();
        return c == null ? null : c.config.hubLink;
    }

    @Override public String base() {
        HubEndpoint h = endpoint();
        return h == null ? null : h.httpBase();
    }

    @Override public String node() {
        GatewayCore c = CoreHolder.current();
        return c == null || c.hubLink == null ? null : c.hubLink.status().nodeName;
    }

    private OkHttpClient client(HubEndpoint h) {
        if (http == null || httpFor != h) {
            http = OkHttpConnector.httpClient(h).newBuilder().connectTimeout(10, TimeUnit.SECONDS).readTimeout(20, TimeUnit.SECONDS).build();
            httpFor = h;
        }
        return http;
    }

    @Override public MarketRepository.Response get(String path) throws IOException { return call(path, null); }

    @Override public MarketRepository.Response put(String path, String body) throws IOException { return call(path, body); }

    private MarketRepository.Response call(String path, String putBody) throws IOException {
        HubEndpoint h = endpoint();
        if (h == null) throw new IOException("not linked to a hub");
        Request.Builder b = new Request.Builder().url(h.httpBase() + path).header("Authorization", "Bearer " + h.token)
                .header("Accept", "application/json");
        if (putBody != null) b.put(RequestBody.create(putBody, JSON));
        try (Response r = client(h).newCall(b.build()).execute()) {
            return new MarketRepository.Response(r.code(), HttpBodies.utf8(r.body(), HttpBodies.MAX_JSON));
        }
    }
}
