// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import java.io.IOException;

import dev.kinherd.app.ui.MarketRepository;

/** The marketplace card's hub calls, through {@link HubHttp} of the running core; called off the main thread. */
final class HubMarketClient implements MarketRepository.Hub {
    @Override public String base() {
        GatewayCore c = CoreHolder.current();
        return c == null || c.config.hubLink == null ? null : c.config.hubLink.httpBase();
    }

    @Override public String node() {
        GatewayCore c = CoreHolder.current();
        return c == null || c.hubLink == null ? null : c.hubLink.status().nodeName;
    }

    @Override public MarketRepository.Response get(String path) throws IOException { return response(HubHttp.of(CoreHolder.current()).get(path)); }

    @Override public MarketRepository.Response put(String path, String body) throws IOException {
        return response(HubHttp.of(CoreHolder.current()).put(path, body));
    }

    private static MarketRepository.Response response(HubHttp.Answer a) { return new MarketRepository.Response(a.code, a.body); }
}
