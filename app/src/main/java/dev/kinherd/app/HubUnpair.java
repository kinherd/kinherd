// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import dev.kinherd.app.node.HubEndpoint;
import dev.kinherd.app.node.NodeProtocol;
import dev.kinherd.app.node.OkHttpConnector;
import dev.kinherd.app.pair.HubPin;
import dev.kinherd.app.pair.TokenVault;

import java.io.File;
import java.io.IOException;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.TimeUnit;

import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;

/**
 * A pairing this device has just forgotten, and the request that has its hub remove the old key (docs/PAIRING.md,
 * "Unpairing"). The request goes only to the pinned hub: to the address of the hub link with the pin's certificate,
 * then to the LAN addresses the hub gave for itself.
 */
final class HubUnpair {
    static final String PATH = "/v1/nodes/unpair";
    /** How long each address may take. */
    static final long TIMEOUT_MS = 10_000;

    enum Result {
        REMOVED,
        /** The hub does not accept the key: removed there already, or its account is switched off. */
        REFUSED,
        UNCONFIRMED
    }

    /** What the hub did, and why a removal is {@link Result#UNCONFIRMED}. */
    static final class Answer {
        final Result result;
        final String why;
        Answer(Result result, String why) { this.result = result; this.why = why; }
    }

    private final String token, pin;
    private final List<NodeProtocol.LanEndpoint> lan;

    private HubUnpair(String token, String pin, List<NodeProtocol.LanEndpoint> lan) { this.token = token; this.pin = pin; this.lan = lan; }

    /** Forgets token and pin on this device; returns what to tell the hub afterwards, or null when there was no pairing. */
    static HubUnpair forget(TokenVault vault, File lanFile) {
        String token = vault.get(), pin = vault.pin();
        vault.clear();
        if (token == null && pin == null) return null;
        HubEndpoint hub = hub(token, pin);
        return new HubUnpair(token, pin, hub == null ? new ArrayList<>() : GatewayCore.loadLan(lanFile, hub.url));
    }

    /** The pinned hub, or null when the key or the pin cannot be read. */
    private static HubEndpoint hub(String token, String pinJson) {
        HubPin p = HubPin.fromJson(pinJson);
        if (token == null || p == null || p.unreadable) return null;
        try { return HubEndpoint.of(p.linkOrigin, token, p.certSha256); } catch (IllegalArgumentException e) { return null; }
    }

    /** Asks the hub; never throws. Blocking, up to {@code timeoutMs} for each address. */
    Answer ask(long timeoutMs) {
        HubEndpoint hub = hub(token, pin);
        if (hub == null) return new Answer(Result.UNCONFIRMED, "the old key cannot be read");
        List<HubEndpoint> addresses = new ArrayList<>(List.of(hub));
        for (NodeProtocol.LanEndpoint e : lan) addresses.add(HubEndpoint.of(e.url, token, e.certSha256));
        OkHttpClient base = new OkHttpClient.Builder().callTimeout(timeoutMs, TimeUnit.MILLISECONDS).followRedirects(false).followSslRedirects(false).build();
        String why = null; // that of the hub's own address
        for (HubEndpoint e : addresses) {
            String failed;
            Request r = new Request.Builder().url(e.httpBase() + PATH).header("Authorization", "Bearer " + token)
                    .post(RequestBody.create(new byte[0], null)).build();
            try (Response a = OkHttpConnector.pinnedClient(base, e).newCall(r).execute()) {
                if (a.code() == 200) return new Answer(Result.REMOVED, null);
                if (a.code() == 401) return new Answer(Result.REFUSED, null);
                failed = "it answered " + a.code();
            } catch (IOException | RuntimeException x) {
                failed = x.getMessage() == null ? x.getClass().getSimpleName() : x.getMessage();
            }
            if (why == null) why = failed;
        }
        return new Answer(Result.UNCONFIRMED, why);
    }
}
