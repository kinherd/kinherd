// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.app;

import android.content.Context;
import android.net.nsd.NsdManager;
import android.net.nsd.NsdServiceInfo;

import dev.kinherd.app.peer.DiscoveredGateways;

import java.nio.charset.StandardCharsets;
import java.util.ArrayDeque;
import java.util.Map;

/**
 * mDNS / DNS-SD glue: advertises this gateway while the HTTPS server is listening, as {@code _aigateway._tcp} (a hub)
 * or {@code _aigateway-node._tcp} (a model node), with TXT {@code name}, {@code version}, {@code certSha256}. A hub
 * browses for both into {@link DiscoveredGateways}; a node browses for nothing. Discovered gateways are only
 * displayed, never trusted or routed to. NsdManager resolves one service at a time, so resolves are queued.
 */
final class GatewayNsd {
    static final String TYPE = "_aigateway._tcp", NODE_TYPE = "_aigateway-node._tcp";

    private final NsdManager nsd;
    private final GatewayLog log;
    private NsdManager.RegistrationListener registration; // guarded by this
    private final java.util.List<NsdManager.DiscoveryListener> discovery = new java.util.ArrayList<>(); // guarded by this
    private DiscoveredGateways sink;                       // guarded by this
    private final ArrayDeque<NsdServiceInfo> toResolve = new ArrayDeque<>();
    private final ArrayDeque<String> toResolveKind = new ArrayDeque<>();
    private boolean resolving;

    GatewayNsd(Context ctx, GatewayLog log) {
        this.nsd = ctx.getSystemService(NsdManager.class);
        this.log = log;
    }

    /** @param type {@link #TYPE} for a hub, {@link #NODE_TYPE} for a model node */
    synchronized void advertise(String type, String name, int port, String version, String certSha256) {
        stopAdvertising();
        NsdServiceInfo info = new NsdServiceInfo();
        info.setServiceName(name);
        info.setServiceType(type);
        info.setPort(port);
        info.setAttribute("name", name);
        info.setAttribute("version", version);
        if (certSha256 != null) info.setAttribute("certSha256", certSha256);
        registration = new NsdManager.RegistrationListener() {
            @Override public void onServiceRegistered(NsdServiceInfo i) { log.line("mDNS: advertising " + i.getServiceName() + "." + type); }
            @Override public void onRegistrationFailed(NsdServiceInfo i, int err) { log.line("mDNS: advertise failed (" + err + ")"); }
            @Override public void onServiceUnregistered(NsdServiceInfo i) {}
            @Override public void onUnregistrationFailed(NsdServiceInfo i, int err) {}
        };
        try { nsd.registerService(info, NsdManager.PROTOCOL_DNS_SD, registration); }
        catch (RuntimeException e) { registration = null; log.line("mDNS: advertise failed: " + e); }
    }

    synchronized void stopAdvertising() {
        if (registration == null) return;
        try { nsd.unregisterService(registration); } catch (RuntimeException ignored) {}
        registration = null;
    }

    /** Hub mode: browses for other hubs and for model nodes. */
    synchronized void discover(DiscoveredGateways into) {
        stopDiscovery();
        sink = into;
        browse(TYPE, DiscoveredGateways.HUB);
        browse(NODE_TYPE, DiscoveredGateways.NODE);
    }

    private void browse(String type, String kind) {
        NsdManager.DiscoveryListener l = new NsdManager.DiscoveryListener() {
            @Override public void onDiscoveryStarted(String t) {}
            @Override public void onDiscoveryStopped(String t) {}
            @Override public void onStartDiscoveryFailed(String t, int err) { log.line("mDNS: discovery of " + type + " failed (" + err + ")"); }
            @Override public void onStopDiscoveryFailed(String t, int err) {}
            @Override public void onServiceFound(NsdServiceInfo i) { queueResolve(i, kind); }
            @Override public void onServiceLost(NsdServiceInfo i) {
                DiscoveredGateways s = sinkOrNull();
                if (s != null) s.lost(kind, i.getServiceName());
            }
        };
        try { nsd.discoverServices(type, NsdManager.PROTOCOL_DNS_SD, l); discovery.add(l); }
        catch (RuntimeException e) { log.line("mDNS: discovery of " + type + " failed: " + e); }
    }

    synchronized void stopDiscovery() {
        for (NsdManager.DiscoveryListener l : discovery) try { nsd.stopServiceDiscovery(l); } catch (RuntimeException ignored) {}
        discovery.clear();
        if (sink != null) sink.clear();
        sink = null;
        toResolve.clear();
        toResolveKind.clear();
    }

    private synchronized DiscoveredGateways sinkOrNull() { return sink; }

    private synchronized void queueResolve(NsdServiceInfo i, String kind) {
        if (toResolve.size() < 32) { toResolve.add(i); toResolveKind.add(kind); }
        next();
    }

    @SuppressWarnings("deprecation") // resolveService is the API available down to minSdk 30
    private synchronized void next() {
        if (resolving || toResolve.isEmpty() || sink == null) return;
        resolving = true;
        String kind = toResolveKind.poll();
        nsd.resolveService(toResolve.poll(), new NsdManager.ResolveListener() {
            @Override public void onResolveFailed(NsdServiceInfo i, int err) { done(); }
            @Override public void onServiceResolved(NsdServiceInfo i) {
                DiscoveredGateways s = sinkOrNull();
                if (s != null && i.getHost() != null) {
                    Map<String, byte[]> a = i.getAttributes();
                    s.found(kind, i.getServiceName(), i.getHost().getHostAddress(), i.getPort(), txt(a, "name"), txt(a, "version"), txt(a, "certSha256"));
                }
                done();
            }
        });
    }

    private synchronized void done() {
        resolving = false;
        next();
    }

    private static String txt(Map<String, byte[]> a, String k) {
        byte[] v = a == null ? null : a.get(k);
        return v == null ? null : new String(v, StandardCharsets.UTF_8);
    }
}
